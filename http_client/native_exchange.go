package http_client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
)

// fasthttp's connection wait has no cancellation hook. a single queue per
// host keeps SDK and native callers in order without leaving late dials.
type hostSlots chan struct{}

func (s hostSlots) release() {
	<-s
}

// fasthttp's connection type is private so the method value supplies T.
// during idle cleanup fasthttp removes idle sockets before decrementing
// their count. keep the same queue position and budget until a slot opens.
func acquireConn[T any](ctx context.Context, host *fasthttp.HostClient, deadline time.Time, closeAfter bool, get func(time.Duration, bool) (T, error)) (T, hostSlots, error) {
	var zero T
	timeout := remaining(deadline)
	if timeout < 0 {
		return zero, nil, fasthttp.ErrTimeout
	}
	transport, ok := host.Transport.(responseTransport)
	if !ok || transport.slots == nil {
		conn, err := get(timeout, closeAfter)

		return conn, nil, err
	}
	wait := transport.waitTimeout
	timeoutErr := fasthttp.ErrNoFreeConns
	if timeout > 0 && timeout < wait {
		wait = timeout
		timeoutErr = fasthttp.ErrTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case transport.slots <- struct{}{}:
	case <-ctx.Done():
		return zero, nil, ctx.Err()
	case <-timer.C:
		return zero, nil, timeoutErr
	}
	for {
		timeout = remaining(deadline)
		if timeout < 0 {
			transport.slots.release()

			return zero, nil, fasthttp.ErrTimeout
		}
		conn, err := get(timeout, closeAfter)
		if err == nil {
			return conn, transport.slots, nil
		}
		if !errors.Is(err, fasthttp.ErrNoFreeConns) {
			transport.slots.release()

			return zero, nil, err
		}
		const cleanupInterval = 5 * time.Millisecond
		select {
		case <-time.After(cleanupInterval):
			continue
		case <-ctx.Done():
			err = ctx.Err()
		case <-timer.C:
			err = timeoutErr
		}
		transport.slots.release()

		return zero, nil, err
	}
}

type nativeDeadlineKey struct{}

type nativeBudget struct {
	timeout  time.Duration
	deadline time.Time
}

func phaseDeadline(deadline time.Time, timeout time.Duration) time.Time {
	if timeout <= 0 || !deadline.IsZero() && time.Until(deadline) <= timeout {
		return deadline
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	until, _ := ctx.Deadline()

	return until
}

func remaining(deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return 0
	}

	return time.Until(deadline)
}

// a slot can outlive the request that reserved it. only the current owner
// supplies the dial deadline. a failed dial never enters the write retry path.
func nativeRoundTrip(host *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response, deadline time.Time) (bool, error) {
	slot, slots, err := acquireConn(context.Background(), host, deadline, req.ConnectionClose(), host.AcquireConn)
	if err != nil {
		return false, err
	}
	defer func() {
		if slots != nil {
			slots.release()
		}
	}()
	conn := slot.Conn()
	retry, err := prepareNative(host, conn, deadline)
	if err != nil {
		host.CloseConn(slot)

		return retry, err
	}
	expired := host.MaxConnDuration > 0 && time.Since(slot.CreatedTime()) > host.MaxConnDuration
	if expired && !req.ConnectionClose() {
		req.SetConnectionClose()
		defer req.Header.ResetConnectionClose()
	}
	resp.ParseNetConn(conn)
	writer := host.AcquireWriter(conn)
	err = req.Write(writer)
	if err == nil {
		err = writer.Flush()
	}
	host.ReleaseWriter(writer)
	if err != nil {
		host.CloseConn(slot)
		if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
			return true, fasthttp.ErrTimeout
		}

		return true, err
	}
	if err = conn.SetReadDeadline(phaseDeadline(deadline, host.ReadTimeout)); err != nil {
		host.CloseConn(slot)

		return true, err
	}
	reader := host.AcquireReader(conn)
	wire := fasthttp.AcquireResponse()
	wire.SkipBody = req.Header.IsHead()
	wire.StreamBody = true
	err = wire.Read(reader)
	wire.Header.CopyTo(&resp.Header)
	discard := err != nil || expired || req.ConnectionClose() || resp.ConnectionClose() || resp.StatusCode() == fasthttp.StatusSwitchingProtocols
	release := func(done bool) {
		fasthttp.ReleaseResponse(wire)
		host.ReleaseReader(reader)
		if !done || discard || resp.ConnectionClose() {
			host.CloseConn(slot)
		} else {
			host.ReleaseConn(slot)
		}
	}
	if err == nil && req.Header.IsConnect() && resp.StatusCode() >= fasthttp.StatusOK && resp.StatusCode() < fasthttp.StatusMultipleChoices {
		// the peer has switched protocols and this API does not expose the tunnel
		release(false)

		return false, nil
	}
	if err != nil || !wire.IsBodyStream() {
		release(err == nil)

		return err != nil, err
	}
	length := wire.Header.ContentLength()
	stream := &nativeStream{slots: slots, wire: wire, target: resp, conn: conn, release: release, done: length == 0}
	slots = nil
	resp.SetBodyStream(stream, length)

	return false, nil
}

func prepareNative(host *fasthttp.HostClient, conn net.Conn, deadline time.Time) (bool, error) {
	if pending := unconnected(conn); pending != nil {
		timeout := remaining(deadline)
		if timeout < 0 {
			return false, fasthttp.ErrTimeout
		}
		handshakeDeadline := phaseDeadline(deadline, host.WriteTimeout)
		if err := pending.nativeConnect(timeout); err != nil {
			return false, err
		}
		if secure, ok := conn.(*tls.Conn); ok {
			eager := host.WriteTimeout > 0
			if !eager {
				handshakeDeadline = phaseDeadline(deadline, host.ReadTimeout)
			}
			if err := nativeHandshake(secure, handshakeDeadline, eager); err != nil {
				return !eager, err
			}
		}
	}

	return true, conn.SetWriteDeadline(phaseDeadline(deadline, host.WriteTimeout))
}

// fasthttp treats TLS failures during dialing as non-retryable. with no
// write timeout it performs the handshake as part of the first write.
func nativeHandshake(conn *tls.Conn, deadline time.Time, eager bool) error {
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	err := conn.HandshakeContext(context.Background())
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		if eager {
			return fasthttp.ErrTLSHandshakeTimeout
		}

		return fasthttp.ErrTimeout
	}

	return err
}

// the original response owns fasthttp's stream and reader until the caller
// closes the public response. an interrupted read cannot return to the pool.
type nativeStream struct {
	slots   hostSlots
	wire    *fasthttp.Response
	target  *fasthttp.Response
	conn    net.Conn
	release func(bool)
	mu      sync.Mutex
	done    bool
}

func (s *nativeStream) Read(buf []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wire == nil {
		return 0, io.ErrClosedPipe
	}
	size, err := s.wire.BodyStream().Read(buf)
	if errors.Is(err, io.EOF) {
		s.done = true
		if s.wire.Header.ContentLength() == -1 {
			s.wire.Header.CopyTo(&s.target.Header)
		}
	}

	return size, err
}

func (s *nativeStream) Close() error {
	if !s.mu.TryLock() {
		interruptConn(s.conn)
		s.mu.Lock()
		s.done = false
	}
	defer s.mu.Unlock()
	if s.wire != nil {
		s.release(s.done)
		if s.slots != nil {
			s.slots.release()
		}
		s.wire = nil
	}

	return nil
}
