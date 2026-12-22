package main

import (
	"context"
	"errors"
	"log"
	"net"
	"sync/atomic"
	"time"
)

// publicDNSResolvers are used as a fallback when system name resolution
// fails. Docker's embedded DNS (127.0.0.11) can get stuck answering
// SERVFAIL ("server misbehaving") for extended periods even while host
// connectivity is fine, and no amount of login retrying helps while every
// lookup goes through it. Each resolver below queries its server directly,
// bypassing /etc/resolv.conf entirely.
var publicDNSResolvers = []struct {
	server   string
	resolver *net.Resolver
}{
	{"1.1.1.1", publicResolver("1.1.1.1:53")},
	{"8.8.8.8", publicResolver("8.8.8.8:53")},
}

func publicResolver(address string) *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, address)
		},
	}
}

// dnsFallbackDialContext dials with the system resolver first; when name
// resolution fails it retries through the public DNS servers above before
// giving up, so a broken system resolver cannot wedge the integration
// permanently. Transitions into and out of fallback mode are logged once
// each, so a long outage doesn't flood the log and the recovery is visible.
func dnsFallbackDialContext(dialTimeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: dialTimeout}
	var usingFallback atomic.Bool
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil {
			if usingFallback.Swap(false) {
				log.Println("System DNS resolver recovered - back to normal name resolution")
			}
			return conn, nil
		}
		var dnsErr *net.DNSError
		if !errors.As(err, &dnsErr) {
			// not a resolution problem - connection issues are left to the
			// regular login retry logic
			return nil, err
		}
		host, port, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			return nil, err
		}
		for _, r := range publicDNSResolvers {
			ips, lookupErr := r.resolver.LookupHost(ctx, host)
			if lookupErr != nil {
				continue
			}
			for _, ip := range ips {
				if conn, connErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip, port)); connErr == nil {
					if !usingFallback.Swap(true) {
						log.Printf("System DNS failed (%v) - resolving %s via %s instead", dnsErr, host, r.server)
					}
					return conn, nil
				}
			}
		}
		// all fallbacks exhausted - report the original system resolver error
		return nil, err
	}
}