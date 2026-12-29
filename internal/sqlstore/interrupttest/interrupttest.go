// Package interrupttest interrupts a statement while SQLite is running it,
// as a client disconnecting mid-request does. The driver's connection is
// left broken, and database/sql drops it when it comes back.
//
// A context that ends after a fixed delay doesn't do that reliably: on a
// loaded machine it can end before the statement starts, and the connection
// then stays in the pool (#480). Here the statement itself says it is
// running, through an SQL function this package registers, before anything
// is cancelled.
//
// Only tests import this package (locktest's TestNotInTheBinary). The
// function exists on connections opened after the package is initialised,
// so on every one a test opens.
package interrupttest

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
)

// endless never finishes: its first row calls the function, then it counts
// for ever.
const endless = "WITH RECURSIVE c(x) AS (SELECT interrupttest_running(?) UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c"

var (
	lastID  atomic.Int64
	waiting sync.Map // statement ID -> chan struct{}, closed once it runs
)

func init() {
	sqlite.MustRegisterScalarFunction("interrupttest_running", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		running, ok := waiting.LoadAndDelete(args[0])
		if !ok {
			return nil, fmt.Errorf("no statement %v is waiting to run", args[0])
		}
		close(running.(chan struct{}))
		return int64(1), nil
	})
}

// Statement is an endless statement SQLite is running on a connection.
type Statement struct {
	conn   *sql.Conn
	cancel context.CancelFunc
	result chan error
}

// Start starts an endless statement on c and returns once SQLite is
// running it.
func Start(c *sql.Conn) (*Statement, error) {
	id, running := lastID.Add(1), make(chan struct{})
	waiting.Store(id, running)
	defer waiting.Delete(id)
	ctx, cancel := context.WithCancel(context.Background())
	s := &Statement{conn: c, cancel: cancel, result: make(chan error, 1)}
	go func() {
		var n int64
		s.result <- c.QueryRowContext(ctx, endless, id).Scan(&n)
	}()
	select {
	case <-running:
		return s, nil
	case err := <-s.result:
		cancel()
		return nil, fmt.Errorf("the endless statement never ran: %v", err)
	}
}

// Interrupt cancels the statement and waits for its end. It returns an
// error unless the cancel is what ended it and the driver now reports the
// connection broken, so that database/sql drops it once it is closed.
func (s *Statement) Interrupt() error {
	s.cancel()
	if err := <-s.result; !errors.Is(err, context.Canceled) {
		return fmt.Errorf("the endless statement wasn't interrupted: it ended with %v", err)
	}
	return s.conn.Raw(func(c any) error {
		if v, ok := c.(driver.Validator); !ok || v.IsValid() {
			return errors.New("the interrupted connection still counts as usable, so its pool would keep it")
		}
		return nil
	})
}

// Drop interrupts a statement on one of p's connections and gives the
// connection back, so p drops it.
func Drop(p *sql.DB) error {
	c, err := p.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("no connection to interrupt: %w", err)
	}
	defer c.Close()
	s, err := Start(c)
	if err != nil {
		return err
	}
	return s.Interrupt()
}
