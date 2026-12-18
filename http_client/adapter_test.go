package http_client

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestToFastHTTPRequest(t *testing.T) {
	t.Parallel()

	const target = "/bucket//object%2Fkey?z=2&z=1&space=a%20b"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPut, r.Method)
		assert.Equal(t, "storage.example", r.Host)
		assert.Equal(t, target, r.RequestURI)
		assert.Equal(t, []string{"one", "two"}, r.Header.Values("X-Test"))
		assert.Empty(t, r.Header.Get("X-Old"))
		assert.Empty(t, r.Header.Get("Content-Type"))

		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "payload", string(body))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	body := strings.NewReader("payload")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL+target, body)
	require.NoError(t, err)
	req.Host = "storage.example"
	req.Header["X-Test"] = []string{"one", "two"}

	var dst FastHTTPRequest
	defer dst.Reset()
	dst.Header.Set("X-Old", "stale")
	ToFastHTTPRequest(req, &dst)
	require.True(t, dst.IsBodyStream())
	assert.Equal(t, len("payload"), body.Len())

	client := fasthttp.Client{DisablePathNormalizing: true}
	defer client.CloseIdleConnections()
	var resp fasthttp.Response
	require.NoError(t, client.Do(&dst.Request, &resp))
	assert.Equal(t, http.StatusNoContent, resp.StatusCode())
}

func TestToFastHTTPRequestWriteTo(t *testing.T) {
	t.Parallel()

	const target = "/bucket//object%2Fkey?x=1"
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.test"+target, nil)
	require.NoError(t, err)
	req.Host = "storage.example"
	var dst FastHTTPRequest
	ToFastHTTPRequest(req, &dst)

	var wire bytes.Buffer
	_, err = dst.WriteTo(&wire)
	require.NoError(t, err)
	got, err := http.ReadRequest(bufio.NewReader(&wire))
	require.NoError(t, err)
	defer got.Body.Close()
	assert.Equal(t, req.Host, got.Host)
	assert.Equal(t, target, got.RequestURI)
}

func TestToFastHTTPRequestOptionsAsterisk(t *testing.T) {
	t.Parallel()

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestString(t, w, r.RequestURI)
	}))
	server.Config.DisableGeneralOptionsHandler = true
	server.Start()
	defer server.Close()

	req := &http.Request{Method: http.MethodOptions, URL: &url.URL{
		Scheme: "http", Host: server.Listener.Addr().String(), Path: "*",
	}}
	var dst FastHTTPRequest
	ToFastHTTPRequest(req, &dst)
	client := fasthttp.Client{DisablePathNormalizing: true}
	defer client.CloseIdleConnections()
	var resp fasthttp.Response
	require.NoError(t, client.Do(&dst.Request, &resp))
	assert.Equal(t, "*", string(resp.Body()))
}

func TestToFastHTTPRequestUpdatesDefaultHostOnRedirect(t *testing.T) {
	t.Parallel()

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestString(t, w, r.Host)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.RedirectHandler(target.URL+"/new", http.StatusFound))
	defer origin.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL, nil)
	require.NoError(t, err)
	var dst FastHTTPRequest
	ToFastHTTPRequest(req, &dst)

	client := fasthttp.Client{}
	defer client.CloseIdleConnections()
	var resp fasthttp.Response
	require.NoError(t, client.DoRedirects(&dst.Request, &resp, 5))
	assert.Equal(t, target.Listener.Addr().String(), string(resp.Body()))
}

func TestToFastHTTPRequestPreservesSignedRedirectTarget(t *testing.T) {
	t.Parallel()

	const signed = "/signed//a%2Fb?sig=q%2B1&part=2&part=1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == "/start" {
			w.Header().Set("Location", signed)
			w.WriteHeader(http.StatusFound)

			return
		}
		writeTestString(t, w, r.RequestURI)
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/start", nil)
	require.NoError(t, err)
	var dst FastHTTPRequest
	ToFastHTTPRequest(req, &dst)

	client := fasthttp.Client{DisablePathNormalizing: true}
	defer client.CloseIdleConnections()
	var resp fasthttp.Response
	require.NoError(t, client.DoRedirects(&dst.Request, &resp, 1))
	assert.Equal(t, signed, string(resp.Body()))
}

func TestToFastHTTPRequestKeepsTLSAfterRequestURI(t *testing.T) {
	t.Parallel()

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeTestString(t, w, r.Host)
	}))
	defer server.Close()
	transport, ok := server.Client().Transport.(*http.Transport)
	require.True(t, ok)
	client := fasthttp.Client{TLSConfig: transport.TLSClientConfig.Clone()}
	defer client.CloseIdleConnections()

	for _, host := range []string{server.Listener.Addr().String(), "localhost:1"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/path?q=1", nil)
		require.NoError(t, err)
		req.Host = host
		var dst FastHTTPRequest
		ToFastHTTPRequest(req, &dst)

		// Reading the request target for logging must not change the dial address.
		assert.Equal(t, server.Listener.Addr().String(), string(dst.Host()))
		assert.Equal(t, "/path?q=1", string(dst.RequestURI()))
		var resp fasthttp.Response
		require.NoError(t, client.Do(&dst.Request, &resp))
		assert.Equal(t, host, string(resp.Body()))
	}
}

func TestToHTTPResponseOwnsBufferedData(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com", nil)
	require.NoError(t, err)
	src := fasthttp.AcquireResponse()
	src.SetStatusCode(http.StatusCreated)
	src.Header.SetStatusMessage([]byte("Stored"))
	src.Header.SetProtocol([]byte("HTTP/1.0"))
	src.Header.Add("Set-Cookie", "first=1")
	src.Header.Add("Set-Cookie", "second=2")
	src.SetConnectionClose()
	src.SetBodyString("created")
	resp := ToHTTPResponse(src, req)
	// Overwrite the same buffers before releasing them to make aliasing deterministic.
	src.SetBodyString("changed")
	src.Header.Reset()
	src.Header.Add("Set-Cookie", "other=3")
	fasthttp.ReleaseResponse(src)

	require.NotNil(t, resp)
	defer resp.Body.Close()
	assert.Same(t, req, resp.Request)
	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, "201 Stored", resp.Status)
	assert.Equal(t, "HTTP/1.0", resp.Proto)
	assert.Equal(t, 1, resp.ProtoMajor)
	assert.Zero(t, resp.ProtoMinor)
	assert.True(t, resp.Close)
	assert.Equal(t, []string{"first=1", "second=2"}, resp.Header.Values("Set-Cookie"))
	assert.Equal(t, int64(7), resp.ContentLength)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "created", string(data))
}

func TestToHTTPResponseChunked(t *testing.T) {
	t.Parallel()

	const wire = "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nTrailer: X-Checksum, x-sign\r\n\r\n" +
		"3\r\nabc\r\n0\r\nX-Checksum: 123\r\n\r\n"
	var src fasthttp.Response
	require.NoError(t, src.Read(bufio.NewReader(strings.NewReader(wire))))
	resp := ToHTTPResponse(&src, nil)
	require.NotNil(t, resp)
	defer resp.Body.Close()
	assert.Equal(t, int64(-1), resp.ContentLength)
	assert.Equal(t, []string{"chunked"}, resp.TransferEncoding)
	assert.Empty(t, resp.Header.Get("Transfer-Encoding"))
	assert.Empty(t, resp.Header.Get("Trailer"))
	assert.Equal(t, http.Header{"X-Checksum": {"123"}, "X-Sign": nil}, resp.Trailer)
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "abc", string(data))
}

func TestToHTTPResponseKeepsTrailerHeaderWithoutChunking(t *testing.T) {
	t.Parallel()

	const wire = "HTTP/1.1 200 OK\r\nContent-Length: 3\r\nTrailer: X-Sign\r\n\r\nabc"
	var src fasthttp.Response
	require.NoError(t, src.Read(bufio.NewReader(strings.NewReader(wire))))
	resp := ToHTTPResponse(&src, nil)
	require.NotNil(t, resp)
	defer resp.Body.Close()
	assert.Equal(t, "X-Sign", resp.Header.Get("Trailer"))
	assert.Nil(t, resp.Trailer)
}

func TestToHTTPResponseMetadata(t *testing.T) {
	t.Parallel()

	for _, wire := range []string{
		"HTTP/1.1 304 Not Modified\r\nTransfer-Encoding: chunked\r\n\r\n",
		"HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 3\r\n\r\nabc",
		"HTTP/1.0 200 OK\r\nConnection: close\r\nContent-Length: 3\r\n\r\nabc",
	} {
		want, err := http.ReadResponse(bufio.NewReader(strings.NewReader(wire)), nil)
		require.NoError(t, err)
		require.NoError(t, want.Body.Close())
		var src fasthttp.Response
		require.NoError(t, src.Read(bufio.NewReader(strings.NewReader(wire))))
		got := ToHTTPResponse(&src, nil)
		require.NotNil(t, got)
		require.NoError(t, got.Body.Close())
		assert.Equal(t, want.Close, got.Close, wire)
		assert.Equal(t, want.Header, got.Header, wire)
		assert.Equal(t, want.TransferEncoding, got.TransferEncoding, wire)
		assert.Equal(t, want.ContentLength, got.ContentLength, wire)
	}
}

func TestToHTTPResponseHead(t *testing.T) {
	t.Parallel()

	var src fasthttp.Response
	src.Header.SetContentLength(123)
	resp := ToHTTPResponse(&src, &http.Request{Method: http.MethodHead})
	require.NotNil(t, resp)
	defer resp.Body.Close()
	assert.Equal(t, "200 OK", resp.Status)
	assert.Equal(t, int64(123), resp.ContentLength)
	assert.Equal(t, http.NoBody, resp.Body)
}

func TestToHTTPResponseLeavesStreamUntouched(t *testing.T) {
	t.Parallel()

	var src fasthttp.Response
	stream := bytes.NewBufferString("stream")
	src.SetBodyStream(stream, -1)
	resp := ToHTTPResponse(&src, nil)
	if resp != nil {
		defer resp.Body.Close()
		t.Fatal("expected a streaming response to be rejected")
	}
	assert.True(t, src.IsBodyStream())
	assert.Equal(t, "stream", stream.String())
	require.NoError(t, src.CloseBodyStream())
}

func TestToHTTPResponsePreservesContentTypePresence(t *testing.T) {
	t.Parallel()

	for _, contentType := range []string{"", "text/plain; charset=utf-8", "application/json"} {
		var src fasthttp.Response
		wire := "HTTP/1.1 204 No Content\r\n"
		if contentType != "" {
			wire += "Content-Type: " + contentType + "\r\n"
		}
		require.NoError(t, src.Read(bufio.NewReader(strings.NewReader(wire+"\r\n"))))
		before := string(src.Header.ContentType())
		resp := ToHTTPResponse(&src, nil)
		require.NotNil(t, resp)
		assert.Equal(t, contentType, resp.Header.Get("Content-Type"))
		assert.Equal(t, before, string(src.Header.ContentType()), "mapping must not mutate the source")
		require.NoError(t, resp.Body.Close())
	}
}
