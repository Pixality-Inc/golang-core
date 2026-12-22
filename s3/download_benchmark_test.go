package s3

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/stretchr/testify/require"
)

// BenchmarkDownloadBuffer measures the HTTP/1 read buffer through MinIO's
// HEAD and streaming GET against a local S3-compatible endpoint.
func BenchmarkDownloadBuffer(b *testing.B) {
	data := make([]byte, 8<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("Last-Modified", "Wed, 14 Oct 2026 13:45:53 GMT")
		w.Header().Set("ETag", r2FakeEtag)
		if r.Method == http.MethodGet {
			if _, err := w.Write(data); err != nil {
				b.Error(err)
			}
		}
	}))
	defer server.Close()

	for _, size := range []int{0, 64 << 10} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			transport := newS3Transport(sourceResponseHeaderTimeout)
			transport.ReadBufferSize = size
			defer transport.CloseIdleConnections()

			client, err := minio.New(strings.TrimPrefix(server.URL, "http://"), &minio.Options{
				Creds:        credentials.NewStaticV4("", "", ""),
				Region:       "us-east-1",
				Transport:    transport,
				BucketLookup: minio.BucketLookupPath,
			})
			require.NoError(b, err)
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				obj, err := client.GetObject(b.Context(), "bucket", "object", minio.GetObjectOptions{})
				require.NoError(b, err)
				_, err = obj.Stat()
				require.NoError(b, err)
				n, err := io.Copy(io.Discard, obj)
				require.NoError(b, obj.Close())
				require.NoError(b, err)
				require.Equal(b, int64(len(data)), n)
			}
		})
	}
}
