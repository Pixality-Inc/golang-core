package http_client

import (
	"bytes"
	"io"
	"net/http"
	"strconv"

	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpadaptor"
)

// FastHTTPRequest keeps the parsed dial address intact when inspecting the target.
// Pass &req.Request to fasthttp.Client.Do. Do not copy a request after first use.
type FastHTTPRequest struct {
	fasthttp.Request
}

// RequestURI reads the target without resetting the scheme and host, unlike
// fasthttp.Request.RequestURI. The returned bytes belong to the request.
func (r *FastHTTPRequest) RequestURI() []byte {
	return r.URI().RequestURI()
}

// ToFastHTTPRequest resets dst and attaches src.Body without reading it.
// Writing or resetting dst closes the body. The caller handles context and timeouts.
// Set Client.DisablePathNormalizing for signed paths and OPTIONS *.
func ToFastHTTPRequest(src *http.Request, dst *FastHTTPRequest) {
	dst.Reset()
	fasthttpadaptor.ConvertNetHTTPRequestToFastHTTPRequest(src, &dst.Request)

	uri := dst.URI()
	uri.DisablePathNormalizing = true
	dst.DisableRedirectPathNormalizing = true

	// An explicit Host header must not change the dial address.
	if src.URL != nil && src.URL.Host != "" {
		dst.UseHostHeader = src.Host != "" && src.Host != src.URL.Host
		uri.SetHost(src.URL.Host)
	}
}

func responseHeaders(src *fasthttp.ResponseHeader) http.Header {
	headers := make(http.Header)
	for key, value := range src.All() {
		headers.Add(string(key), string(value))
	}

	return headers
}

func appendTrailers(dst http.Header, src *fasthttp.ResponseHeader) {
	for key := range src.Trailers() {
		for _, value := range src.PeekAllTrailer(string(key)) {
			dst.Add(string(key), string(value))
		}
	}
}

// ToHTTPResponse copies a buffered response so src can be released immediately.
// It returns nil for a streaming body without consuming or closing it.
func ToHTTPResponse(src *fasthttp.Response, req *http.Request) *http.Response {
	if src.IsBodyStream() {
		return nil
	}

	code := src.StatusCode()
	message := string(src.Header.StatusMessage())
	if message == "" {
		message = http.StatusText(code)
	}

	// All otherwise synthesizes Content-Type when the peer omitted it.
	var header fasthttp.ResponseHeader
	src.Header.CopyTo(&header)
	header.SetNoDefaultContentType(true)

	resp := &http.Response{
		Request:    req,
		StatusCode: code,
		Status:     strconv.Itoa(code) + " " + message,
		Proto:      string(src.Header.Protocol()),
		Close:      src.ConnectionClose(),
		Header:     responseHeaders(&header),
		Body:       http.NoBody,
	}
	resp.ProtoMajor, resp.ProtoMinor, _ = http.ParseHTTPVersion(resp.Proto)
	if resp.Close && resp.ProtoAtLeast(1, 1) {
		resp.Header.Del("Connection")
	}
	if encoding := resp.Header.Values("Transfer-Encoding"); len(encoding) > 0 {
		resp.TransferEncoding = encoding
		resp.Header.Del("Transfer-Encoding")
	}

	if req != nil && req.Method == http.MethodHead {
		resp.ContentLength = max(-1, int64(src.Header.ContentLength()))
	} else if code >= 200 && code != http.StatusNoContent && code != http.StatusNotModified {
		body := src.Body()
		resp.ContentLength = int64(len(body))
		if len(resp.TransferEncoding) > 0 {
			resp.ContentLength = -1
		}
		if len(body) > 0 {
			resp.Body = io.NopCloser(bytes.NewReader(bytes.Clone(body)))
		}
	}

	chunked := len(resp.TransferEncoding) > 0 && resp.TransferEncoding[0] == "chunked"
	if chunked && resp.Header.Get("Trailer") != "" {
		resp.Header.Del("Trailer")
		resp.Trailer = make(http.Header)
		// net/http keeps declared trailers even when the peer omits their values.
		for key := range header.Trailers() {
			resp.Trailer[http.CanonicalHeaderKey(string(key))] = nil
		}
		appendTrailers(resp.Trailer, &header)
	}

	return resp
}
