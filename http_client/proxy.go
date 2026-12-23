package http_client

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

func proxyDialer(host *fasthttp.HostClient) (proxy.ContextDialer, error) {
	config := httpproxy.FromEnvironment()
	if config.HTTPProxy == "" && config.HTTPSProxy == "" {
		return nil, nil
	}
	target := &url.URL{Scheme: httpScheme, Host: host.Addr}
	if host.IsTLS {
		target.Scheme = httpsScheme
	}
	upstream, err := config.ProxyFunc()(target)
	if err != nil || upstream == nil {
		return nil, err
	}

	var dial proxy.ContextDialer
	switch upstream.Scheme {
	case httpScheme:
		dial = &connectDialer{upstream: upstream, readBufferSize: host.ReadBufferSize}
	case "socks5", "socks5h":
		socks, err := proxy.FromURL(upstream, new(net.Dialer))
		if err != nil {
			return nil, err
		}
		var ok bool
		dial, ok = socks.(proxy.ContextDialer)
		if !ok {
			return nil, errors.ErrUnsupported
		}
	default:
		return nil, fmt.Errorf("proxy scheme %q: %w", upstream.Scheme, errors.ErrUnsupported)
	}

	return dial, nil
}

type connectDialer struct {
	upstream       *url.URL
	readBufferSize int
}

// the TCP dial and CONNECT share the remaining request budget
func (d *connectDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if strings.ContainsAny(addr, "\r\n") {
		return nil, errInvalidRequest
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, fasthttp.AddMissingPort(d.upstream.Host, false))
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	err = d.connect(ctx, conn, addr)
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()

		return nil, err
	}

	return conn, nil
}

func (d *connectDialer) connect(ctx context.Context, conn net.Conn, addr string) error {
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	var header fasthttp.RequestHeader
	header.SetMethod(fasthttp.MethodConnect)
	header.SetRequestURI(addr)
	header.SetHost(addr)
	if user := d.upstream.User; user != nil {
		password, _ := user.Password()
		auth := base64.StdEncoding.EncodeToString([]byte(user.Username() + ":" + password))
		header.Set(fasthttp.HeaderProxyAuthorization, "Basic "+auth)
	}
	if _, err := header.WriteTo(conn); err != nil {
		return err
	}

	var response fasthttp.Response
	response.SkipBody = true
	if err := response.Read(bufio.NewReaderSize(conn, d.readBufferSize)); err != nil {
		return err
	}
	if response.StatusCode() != fasthttp.StatusOK {
		return fmt.Errorf("proxy CONNECT returned %d: %w", response.StatusCode(), ErrNon200HttpCode)
	}

	return conn.SetDeadline(time.Time{})
}
