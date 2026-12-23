package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"

	"github.com/pkg/sftp"
)

// Classes of a destination failure (#391). A log line, health message or
// status names one, never an error's own text, which can carry a URL, a
// server's message or a response body.
const (
	ClassTimeout      = "timeout"
	ClassAuth         = "auth"
	ClassNetwork      = "network"
	ClassRemoteStatus = "remote status"
	ClassLocal        = "local"
	ClassBacklog      = "backlog"
	ClassOther        = "other"
)

// Failure is one destination's failure: its configured name and kind, a
// class and a detail from a fixed vocabulary. The cause stays reachable
// for errors.Is and errors.As, but Error never prints it.
type Failure struct {
	Destination, Kind, Class, Detail string
	err                              error
}

func (f *Failure) Error() string {
	s := fmt.Sprintf("destination %s (%s): %s", f.Destination, f.Kind, f.Class)
	if f.Detail != "" {
		s += ": " + f.Detail
	}
	return s
}

func (f *Failure) Unwrap() error { return f.err }

// Summary is the class and detail, as a log line or health message
// shows them: "network (connection closed)".
func (f *Failure) Summary() string {
	if f.Detail == "" {
		return f.Class
	}
	return f.Class + " (" + f.Detail + ")"
}

func newFailure(d Destination, err error) *Failure {
	class, detail := classify(err)
	return &Failure{Destination: d.Name, Kind: d.Kind, Class: class, Detail: detail, err: err}
}

// Failures lists the destination failures in an upload's error, which
// joins them.
func Failures(err error) []*Failure {
	var out []*Failure
	var walk func(error)
	walk = func(e error) {
		if f, ok := e.(*Failure); ok {
			out = append(out, f)
			return
		}
		switch u := e.(type) {
		case interface{ Unwrap() []error }:
			for _, x := range u.Unwrap() {
				walk(x)
			}
		case interface{ Unwrap() error }:
			walk(u.Unwrap())
		}
	}
	if err != nil {
		walk(err)
	}
	return out
}

// Errors the stores and the shipper return, each with its class.
var (
	errRootMissing      = errors.New("destination root missing")
	errInvalidName      = errors.New("invalid object name")
	errUnreadableList   = errors.New("s3 list: unreadable response")
	errHostKeyMismatch  = errors.New("sftp: host key mismatch")
	errBacklogDropped   = errors.New("backlog over its cap, dropped")
	errWaitingNewGen    = errors.New("waiting for a new generation after its backlog was dropped")
	errSealFailing      = errors.New("the stream's newest commits couldn't be sealed")
	errFilesChanged     = errors.New("the database's files changed under the server")
	errChangedWhileRead = errors.New("sftp: object changed while read")
	errNoSFTP           = errors.New("the server refused the sftp subsystem")
)

// credentialsError is a destination whose secret is missing or unusable.
type credentialsError struct{ msg string }

func (e credentialsError) Error() string { return e.msg }

// configError is a destination whose configuration is invalid.
type configError struct{ err error }

func (e configError) Error() string { return e.err.Error() }
func (e configError) Unwrap() error { return e.err }

// authError is an SSH handshake refused after the host key was accepted.
type authError struct{ err error }

func (e authError) Error() string { return "sftp: authentication refused: " + e.err.Error() }
func (e authError) Unwrap() error { return e.err }

// deadlineError is an operation that ran past its deadline. A connection
// cut by its own deadline fails as "connection lost", so the store wraps
// any failure that ends after the deadline in this.
type deadlineError struct{ err error }

func (e deadlineError) Error() string {
	return "no answer within the operation's deadline: " + e.err.Error()
}
func (e deadlineError) Unwrap() error { return e.err }

// s3StatusError is an S3 answer other than 2xx: its status and S3's error
// code, never the body.
type s3StatusError struct {
	op     string
	status int
	code   string
}

func (e *s3StatusError) Error() string {
	if e.code != "" {
		return fmt.Sprintf("s3 %s: %d %s", e.op, e.status, e.code)
	}
	return fmt.Sprintf("s3 %s: status %d", e.op, e.status)
}

// detail names the code only from s3Codes: any other is the server's own
// text, which a health message would carry into an agent's context.
func (e *s3StatusError) detail() string {
	if s3AuthCodes[e.code] || s3Codes[e.code] {
		return fmt.Sprintf("%d %s", e.status, e.code)
	}
	return fmt.Sprintf("status %d", e.status)
}

// s3AuthCodes are S3 error codes that mean the credentials or signature
// were refused.
var s3AuthCodes = map[string]bool{"AccessDenied": true, "InvalidAccessKeyId": true, "SignatureDoesNotMatch": true,
	"ExpiredToken": true, "InvalidToken": true, "RequestTimeTooSkewed": true}

// s3Codes are the other S3 error codes a detail may name.
var s3Codes = map[string]bool{"NoSuchBucket": true, "NoSuchKey": true, "SlowDown": true, "InternalError": true,
	"ServiceUnavailable": true, "RequestTimeout": true, "EntityTooLarge": true, "QuotaExceeded": true,
	"AccountProblem": true, "InvalidBucketName": true, "InvalidRequest": true, "XAmzContentSHA256Mismatch": true,
	"BadDigest": true, "MethodNotAllowed": true, "NotImplemented": true, "OperationAborted": true,
	"PermanentRedirect": true, "TemporaryRedirect": true, "PreconditionFailed": true, "InvalidArgument": true}

// sftpCodes names the SFTP status codes a server can answer with.
var sftpCodes = map[uint32]string{2: "no such file", 3: "permission denied", 4: "failure", 5: "bad message",
	8: "unsupported", 9: "invalid handle", 10: "no such path", 11: "file exists", 12: "write protected",
	13: "no media", 14: "no space", 15: "quota exceeded", 16: "unknown principal", 17: "lock conflict",
	18: "directory not empty", 19: "not a directory", 20: "invalid filename", 21: "link loop"}

// classify reads typed errors and sentinels only. Order matters: a
// deadline first, then what the handshake decided, then the network.
func classify(err error) (class, detail string) {
	var s3e *s3StatusError
	var se *sftp.StatusError
	var dnsErr *net.DNSError
	var opErr *net.OpError
	var netErr net.Error
	switch {
	case errors.As(err, new(deadlineError)), errors.Is(err, context.DeadlineExceeded):
		return ClassTimeout, "no answer within the deadline"
	case errors.As(err, &netErr) && netErr.Timeout():
		return ClassTimeout, "no answer within the deadline"
	case errors.Is(err, errHostKeyMismatch):
		return ClassAuth, "host key mismatch"
	case errors.As(err, new(authError)):
		return ClassAuth, "key refused"
	case errors.As(err, new(credentialsError)):
		return ClassAuth, "credentials missing or invalid"
	case errors.As(err, &s3e):
		if s3e.status == 401 || s3e.status == 403 || s3AuthCodes[s3e.code] {
			return ClassAuth, s3e.detail()
		}
		return ClassRemoteStatus, s3e.detail()
	case errors.As(err, new(configError)):
		return ClassLocal, "invalid destination"
	case errors.Is(err, errRootMissing):
		return ClassRemoteStatus, "destination root missing"
	case errors.Is(err, errUnreadableList):
		return ClassRemoteStatus, "unreadable listing"
	case errors.Is(err, errChangedWhileRead):
		return ClassRemoteStatus, "object changed while read"
	case errors.Is(err, errNoSFTP):
		return ClassRemoteStatus, "sftp unavailable"
	case errors.Is(err, errInvalidName):
		return ClassLocal, "invalid object name"
	case errors.Is(err, errTooLarge):
		return ClassLocal, "object over the limit"
	case errors.Is(err, errSealFailing):
		return ClassLocal, "seal failing"
	case errors.Is(err, errFilesChanged):
		return ClassLocal, "database files changed"
	case errors.Is(err, errBacklogDropped):
		return ClassBacklog, "backlog dropped"
	case errors.Is(err, errWaitingNewGen):
		return ClassBacklog, "waiting for a new generation"
	case errors.Is(err, sftp.ErrSSHFxConnectionLost), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return ClassNetwork, "connection closed"
	case errors.Is(err, syscall.ECONNREFUSED):
		return ClassNetwork, "connection refused"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED):
		return ClassNetwork, "connection reset"
	case errors.Is(err, syscall.EPIPE):
		return ClassNetwork, "broken pipe"
	case errors.As(err, &dnsErr):
		return ClassNetwork, "name not resolved"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH), errors.As(err, &opErr):
		return ClassNetwork, "unreachable"
	case errors.As(err, &se):
		if name, ok := sftpCodes[se.Code]; ok {
			return ClassRemoteStatus, name
		}
		return ClassRemoteStatus, "status"
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS):
		return ClassRemoteStatus, "permission denied"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return ClassRemoteStatus, "no space"
	case errors.Is(err, os.ErrNotExist):
		return ClassRemoteStatus, "no such file"
	}
	return ClassOther, ""
}
