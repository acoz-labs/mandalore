package server

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/acoz-labs/mandalore/internal/fetch"
)

// ChainCodeConfig is the operator's chain-code settings.
type ChainCodeConfig struct {
	// MaxStorageBytes caps every live snapshot of a signet together
	// (default 1 GiB); a capture past it is limit.exceeded.
	MaxStorageBytes int64 `json:"max_storage_bytes,omitempty"`
	// ExtraPorts may be fetched beside 80 and 443.
	ExtraPorts []int `json:"extra_ports,omitempty"`
	// RefusedNetworks are never fetched from, beside every non-public one
	// and the server's own: a NAT router's public address, say (the 3.0.0
	// release notes' owner steps).
	RefusedNetworks []string `json:"refused_networks,omitempty"`
}

const defaultChainCodeStorage = 1 << 30

func (c *ChainCodeConfig) validate() error {
	if c == nil {
		return nil
	}
	if c.MaxStorageBytes < 0 {
		return errors.New("chain_codes.max_storage_bytes must be positive")
	}
	for _, p := range c.ExtraPorts {
		if p < 1 || p > 65535 || p == 80 || p == 443 {
			return fmt.Errorf("chain_codes.extra_ports: %d isn't a port beside 80 and 443", p)
		}
	}
	if _, err := c.refused(); err != nil {
		return err
	}
	return nil
}

func (c *ChainCodeConfig) maxStorage() int64 {
	if c == nil || c.MaxStorageBytes == 0 {
		return defaultChainCodeStorage
	}
	return c.MaxStorageBytes
}

func (c *ChainCodeConfig) ports() []int {
	if c == nil {
		return nil
	}
	return c.ExtraPorts
}

func (c *ChainCodeConfig) refused() ([]netip.Prefix, error) {
	if c == nil {
		return nil, nil
	}
	var out []netip.Prefix
	for _, s := range c.RefusedNetworks {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil {
				return nil, fmt.Errorf("chain_codes.refused_networks: %q isn't an address or CIDR network", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		// An IPv4 network written in mapped form would never match the
		// IPv4 addresses the fetcher checks: refuse it rather than
		// refuse nothing.
		if p.Addr().Is4In6() {
			return nil, fmt.Errorf("chain_codes.refused_networks: write %q as an IPv4 address or network", s)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// fetcherConfig is the production fetcher's configuration: the system's
// resolver and the default dialer with its socket check (Dial nil), the
// operator's extra ports and refused networks.
func fetcherConfig(c Config) (fetch.Config, error) {
	refused, err := c.ChainCodes.refused()
	if err != nil {
		return fetch.Config{}, err
	}
	return fetch.Config{Ports: c.ChainCodes.ports(), Refused: refused, UserAgent: "Mandalore (chain-code capture)"}, nil
}
