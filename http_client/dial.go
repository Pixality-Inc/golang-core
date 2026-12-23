package http_client

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	"github.com/valyala/fasthttp"
	"golang.org/x/net/proxy"
)

// fasthttp reserves a pool slot before dialing and does not pass a context
// to DialTimeout. a fresh slot defers network I/O until its owner is known.
type pendingConn struct {
	net.Conn

	dial    proxy.ContextDialer
	addr    string
	network string
}

func unconnected(conn net.Conn) *pendingConn {
	if secure, ok := conn.(*tls.Conn); ok {
		conn = secure.NetConn()
	}
	if raw, ok := conn.(*pendingConn); ok && raw.Conn == nil {
		return raw
	}

	return nil
}

func configureDial(host *fasthttp.HostClient, useProxy bool) error {
	if host.Dial != nil || host.DialTimeout != nil {
		return nil
	}
	var dial proxy.ContextDialer
	if useProxy {
		var err error
		dial, err = proxyDialer(host)
		if err != nil {
			return err
		}
	}
	network := "tcp"
	if dial == nil && !host.DialDualStack {
		network = "tcp4"
	}
	host.DialTimeout = func(addr string, _ time.Duration) (net.Conn, error) {
		raw := &pendingConn{dial: dial, addr: addr, network: network}
		// with a write timeout fasthttp would start TLS during acquisition
		if host.IsTLS && host.WriteTimeout > 0 {
			cfg := host.TLSConfig.Clone()
			if cfg == nil {
				cfg = new(tls.Config)
			}
			if cfg.ServerName == "" {
				name, _, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				cfg.ServerName = name
			}

			return tls.Client(raw, cfg), nil
		}

		return raw, nil
	}

	return nil
}

func (c *pendingConn) Close() error {
	if c.Conn == nil {
		return nil
	}

	return c.Conn.Close()
}

// the pool grants exclusive ownership until the first successful exchange.
// the SDK supplies its own deadline, independent of any pool wait interval.
func (c *pendingConn) connect(ctx context.Context) error {
	if c.Conn != nil {
		return nil
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, fasthttp.DefaultDialTimeout)
		defer cancel()
	}
	dial := c.dial
	if dial == nil {
		dial = new(net.Dialer)
	}
	conn, err := dial.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return err
	}
	c.Conn = conn

	return nil
}

func (c *pendingConn) nativeConnect(timeout time.Duration) error {
	if c.Conn != nil {
		return nil
	}
	if timeout <= 0 {
		timeout = fasthttp.DefaultDialTimeout
	}
	var err error
	switch {
	case c.dial != nil:
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		err = c.connect(ctx)
	case c.network == "tcp4":
		c.Conn, err = fasthttp.DialTimeout(c.addr, timeout)
	default:
		c.Conn, err = fasthttp.DialDualStackTimeout(c.addr, timeout)
	}

	return err
}

// a TLS close_notify can block for seconds on a stalled peer. cancellation
// must wake both directions before the pool closes the TLS wrapper.
func interruptConn(conn net.Conn) {
	if secure, ok := conn.(*tls.Conn); ok {
		conn = secure.NetConn()
	}
	_ = conn.Close()
}
