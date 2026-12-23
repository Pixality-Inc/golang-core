package http_client

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/valyala/fasthttp"
)

func (call *sdkRequest) roundTrip(host *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) error {
	// HostClient resets this flag before invoking its transport
	req.URI().DisablePathNormalizing = true
	if call.omitUserAgent {
		req.Header.Del(fasthttp.HeaderUserAgent)
	}
	retry, err := call.attempt(host, req, resp)
	if retry {
		resp.Reset()
		_, err = call.attempt(host, req, resp)
	}

	return err
}

func (call *sdkRequest) attempt(host *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	ctx := call.ctx
	if err := ctx.Err(); err != nil {
		return false, err
	}
	pooled, slots, err := acquireConn(ctx, host, time.Time{}, req.ConnectionClose(), host.AcquireConn)
	if err != nil {
		return false, requestError(ctx, err)
	}
	if slots != nil {
		defer slots.release()
	}
	conn := pooled.Conn()
	pending := unconnected(conn)
	// fasthttp can return an unused slot to the pool when a waiter expires
	fresh := pooled.LastUseTime().IsZero() || pending != nil
	if ctx.Err() != nil {
		if fresh {
			host.CloseConn(pooled)
		} else {
			host.ReleaseConn(pooled)
		}

		return false, ctx.Err()
	}
	if pending != nil {
		if err := pending.connect(ctx); err != nil {
			host.CloseConn(pooled)

			return false, requestError(ctx, err)
		}
	}

	replay := !fresh && replayableSDKRequest(req)
	stale, err := call.sdkExchange(host, conn, req, resp)
	err = requestError(ctx, err)
	if err == nil && host.IsTLS {
		call.captureTLSState(conn)
	}
	expired := host.MaxConnDuration > 0 && time.Since(pooled.CreatedTime()) > host.MaxConnDuration
	failed := err != nil || call.bodyErr != nil
	if failed || expired || req.ConnectionClose() || resp.ConnectionClose() || resp.StatusCode() == fasthttp.StatusSwitchingProtocols {
		// closing TLS can block on close_notify even after a complete response
		if host.IsTLS && failed {
			interruptConn(conn)
		} else if host.IsTLS {
			stop := context.AfterFunc(ctx, func() { interruptConn(conn) })
			defer stop()
		}
		host.CloseConn(pooled)
	} else {
		host.ReleaseConn(pooled)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	return replay && stale, err
}

func replayableSDKRequest(req *fasthttp.Request) bool {
	return (req.Header.IsGet() || req.Header.IsHead()) && !req.IsBodyStream() && len(req.Body()) == 0
}

func (call *sdkRequest) captureTLSState(conn net.Conn) {
	if secure, ok := conn.(*tls.Conn); ok {
		state := secure.ConnectionState()
		call.tlsState = &state
	}
}

func connectionClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET)
}

// sdkPhase interrupts both socket I/O and a blocked upload. a started callback
// always fails the phase so its connection cannot return to the shared pool
func sdkPhase(ctx context.Context, timeout time.Duration, conn net.Conn, body *requestBody, run func() error) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		if body != nil {
			// an early final response still needs the read side of the socket
			if err := conn.SetWriteDeadline(time.Unix(1, 0)); err != nil {
				interruptConn(conn)
			}
			body.interrupted.Store(true)
			_ = body.Close()

			return
		}
		interruptConn(conn)
	})
	err := run()
	if !stop() {
		return ctx.Err()
	}
	if ctx.Err() != nil {
		if body == nil {
			interruptConn(conn)
		}

		return ctx.Err()
	}

	return err
}

func (call *sdkRequest) sdkExchange(host *fasthttp.HostClient, conn net.Conn, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	ctx := call.ctx
	// a connection previously used by the native transport may still have deadlines
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return false, err
	}

	if secure, ok := conn.(*tls.Conn); ok {
		handshakeCtx := ctx
		timeout := host.WriteTimeout
		if timeout == 0 {
			timeout = host.ReadTimeout
		}
		if timeout > 0 {
			var cancel context.CancelFunc
			handshakeCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		if err := secure.HandshakeContext(handshakeCtx); err != nil {
			return false, err
		}
	}

	head := req.Header.IsHead()
	if req.IsBodyStream() {
		return false, call.upload(host, conn, req, resp, head)
	}
	err := sdkPhase(ctx, host.WriteTimeout, conn, nil, func() error {
		return call.writeRequest(host, conn, req)
	})
	if err != nil {
		return connectionClosed(err), err
	}

	if err := setReadTimeout(ctx, conn, host.ReadTimeout); err != nil {
		return false, err
	}

	return call.readResponse(host, conn, resp, head, nil)
}

func (call *sdkRequest) writeRequest(host *fasthttp.HostClient, conn net.Conn, req *fasthttp.Request) error {
	writer := host.AcquireWriter(conn)
	defer host.ReleaseWriter(writer)
	if call.uploadBody != nil {
		call.uploadBody.headers = writer
	}
	if err := req.Write(writer); err != nil {
		return err
	}

	return writer.Flush()
}

func setReadTimeout(ctx context.Context, conn net.Conn, timeout time.Duration) error {
	if timeout <= 0 {
		return conn.SetReadDeadline(time.Time{})
	}
	// sdkPhase handles the context deadline without a competing socket timer
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= timeout {
		return conn.SetReadDeadline(time.Time{})
	}

	return conn.SetReadDeadline(phaseDeadline(time.Time{}, timeout))
}

// the writer and the response parser share the socket's read deadline
type uploadState struct {
	net.Conn

	writeFailed bool
	grace       bool
	final       bool
	timeout     time.Duration
	cancel      context.CancelFunc
	ready       chan struct{}
	mu          sync.Mutex
	written     bool
	reading     bool
}

// only a socket write failure can race with a rejection from the peer.
// the body source can independently return network errors.
func (u *uploadState) Write(data []byte) (int, error) {
	n, err := u.Conn.Write(data)
	u.writeFailed = err != nil

	return n, err
}

func (u *uploadState) finishWrite(ctx context.Context, err error) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.written && err == nil {
		return nil
	}
	u.written = true
	if u.final || errors.Is(err, errUploadStopped) {
		return err
	}
	if err == nil {
		if u.reading {
			return nil
		}
		err = setReadTimeout(ctx, u.Conn, u.timeout)
		if err == nil {
			return nil
		}
	} else if u.writeFailed && !errors.Is(err, context.DeadlineExceeded) && u.awaitRejection(ctx) == nil {
		return err
	}
	interruptConn(u.Conn)

	return err
}

func (u *uploadState) awaitRejection(ctx context.Context) error {
	if u.reading {
		if u.hasReadLimit(ctx) {
			return nil
		}

		return u.limitPartialHeaders(ctx)
	}
	const responseGrace = 100 * time.Millisecond
	grace := responseGrace
	if u.timeout > 0 {
		grace = min(grace, u.timeout)
	}
	u.grace = true

	return setReadTimeout(ctx, u.Conn, grace)
}

func (u *uploadState) finishHeaders(ctx context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.final = true
	u.cancel()
	if u.grace {
		// the short wait for a rejection never applies to its response body
		return setReadTimeout(ctx, u.Conn, u.timeout)
	}

	return nil
}

func (u *uploadState) readHeaders(ctx context.Context, reader *bufio.Reader, resp *fasthttp.Response) error {
	const maxInterimResponses = 100
	for count := 0; ; count++ {
		if _, err := reader.Peek(1); err != nil {
			return err
		}
		if err := u.readingHeaders(ctx, true); err != nil {
			return err
		}
		if err := resp.Header.Read(reader); err != nil {
			return err
		}
		status := resp.StatusCode()
		if status >= fasthttp.StatusOK || status == fasthttp.StatusSwitchingProtocols || status < fasthttp.StatusContinue {
			if err := u.finishHeaders(ctx); err != nil {
				return err
			}
			if resp.SkipBody || status < fasthttp.StatusOK || status == fasthttp.StatusNoContent || status == fasthttp.StatusNotModified {
				return nil
			}

			return resp.ReadBody(reader, 0)
		}
		if count >= maxInterimResponses {
			return errInterimResponses
		}
		if err := u.readingHeaders(ctx, false); err != nil {
			return err
		}
		if status == fasthttp.StatusContinue && u.ready != nil {
			close(u.ready)
			u.ready = nil
		}
	}
}

var (
	errInterimResponses = errors.New("too many informational responses")
	errUploadStopped    = errors.New("upload stopped by response reader")
)

// after a socket write failure a partial header still needs a deadline
func (u *uploadState) hasReadLimit(ctx context.Context) bool {
	_, ok := ctx.Deadline()

	return ok || u.timeout > 0
}

func (u *uploadState) limitPartialHeaders(ctx context.Context) error {
	const headerGrace = time.Second
	u.grace = true

	return setReadTimeout(ctx, u.Conn, headerGrace)
}

func (u *uploadState) readingHeaders(ctx context.Context, started bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reading = started
	if u.written {
		if started && u.grace {
			if !u.hasReadLimit(ctx) {
				return u.limitPartialHeaders(ctx)
			}
			u.grace = false

			return setReadTimeout(ctx, u.Conn, u.timeout)
		}

		return nil
	}
	if started {
		return setReadTimeout(ctx, u.Conn, u.timeout)
	}

	// an informational response does not consume the final response budget
	return u.SetReadDeadline(time.Time{})
}

func (call *sdkRequest) upload(host *fasthttp.HostClient, conn net.Conn, req *fasthttp.Request, resp *fasthttp.Response, head bool) error {
	parent := call.ctx
	ctx, stop := context.WithCancelCause(parent)
	cancel := func() { stop(nil) }
	defer cancel()
	var timer *time.Timer
	if host.WriteTimeout > 0 {
		timer = time.AfterFunc(host.WriteTimeout, func() { stop(context.DeadlineExceeded) })
		defer timer.Stop()
	}
	state := &uploadState{Conn: conn, timeout: host.ReadTimeout, cancel: cancel}
	// the length check can block after the payload is already on the wire
	call.uploadBody.sent = func() error {
		if timer != nil {
			timer.Stop()
		}

		return state.finishWrite(parent, nil)
	}
	if req.MayContinue() {
		ready := make(chan struct{})
		state.ready = ready
		call.uploadBody.waitContinue = func() error { return waitForContinue(ctx, ready) }
	}
	written := make(chan error, 1)
	go func() {
		err := sdkPhase(ctx, 0, conn, call.uploadBody, func() error {
			return call.writeRequest(host, state, req)
		})
		if err != nil && ctx.Err() != nil {
			if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				err = context.DeadlineExceeded
			} else {
				err = errUploadStopped
			}
		}
		written <- state.finishWrite(parent, err)
	}()
	_, readErr := call.readResponse(host, conn, resp, head, state)
	cancel()
	writeErr := <-written
	// an early success cannot erase an error the producer reported before Close
	if sourceErr := call.uploadBody.sourceErr; sourceErr != nil && (readErr != nil || resp.StatusCode() >= fasthttp.StatusOK && resp.StatusCode() < fasthttp.StatusMultipleChoices) {
		return sourceErr
	}
	if writeErr != nil {
		resp.SetConnectionClose()
		if readErr != nil && !errors.Is(writeErr, errUploadStopped) {
			return writeErr
		}
	}

	return readErr
}

func (call *sdkRequest) readResponse(host *fasthttp.HostClient, conn net.Conn, resp *fasthttp.Response, head bool, state *uploadState) (bool, error) {
	var stale bool
	err := sdkPhase(call.ctx, 0, conn, nil, func() error {
		reader := host.AcquireReader(conn)
		defer host.ReleaseReader(reader)
		resp.SkipBody = head
		resp.StreamBody = true
		var err error
		if state != nil {
			err = state.readHeaders(call.ctx, reader, resp)
		} else {
			// a partial response must never trigger a replay
			if _, err = reader.Peek(1); err != nil {
				stale = connectionClosed(err)
			} else {
				err = resp.Read(reader)
			}
		}
		resp.StreamBody = false
		if err != nil || !resp.IsBodyStream() {
			return err
		}
		body, err := readResponseBody(resp, host.MaxResponseBodySize)
		resp.SetBodyRaw(body)
		if err != nil {
			call.bodyErr = err
			resp.SetConnectionClose()
		}

		return nil
	})

	return stale, err
}

// the socket can time out before the request timer publishes its error
func requestError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= 0 && ctx.Done() != nil {
		<-ctx.Done()

		return ctx.Err()
	}

	return err
}
