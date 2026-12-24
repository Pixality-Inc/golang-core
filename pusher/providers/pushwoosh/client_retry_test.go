package pushwoosh

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	notifyOkBody = `{"result":{"message_code":"msg-1"}}`
	deviceOkBody = `{"status_code":200,"status_message":"OK","response":{}}`
)

// newRetryClient answers the first requests with failures, one each, and the rest with okBody; the
// returned function gives the bodies of all of them
func newRetryClient(t *testing.T, okBody string, failures ...http.HandlerFunc) (Client, func() []map[string]any) {
	t.Helper()

	var (
		bodiesMu sync.Mutex
		bodies   []map[string]any
	)

	client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any

		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))

		bodiesMu.Lock()
		attempt := len(bodies)
		bodies = append(bodies, body)
		bodiesMu.Unlock()

		if attempt < len(failures) {
			failures[attempt](w, r)

			return
		}

		respondJson(okBody)(w, r)
	})

	return client, func() []map[string]any {
		bodiesMu.Lock()
		defer bodiesMu.Unlock()

		return append([]map[string]any(nil), bodies...)
	}
}

func notify(client Client, messageType MessageType, options ...NotifyOption) (*NotifyResult, error) {
	options = append(options, WithSendAt(time.Now()))

	return client.Notify(context.Background(), AllPlatformTypes, messageType, MessagePayload{}, options...)
}

// a repeat must carry the very same request: the transaction id is what keeps it from being a second push
func TestClient_NotifyRetriesWithSameTransactionId(t *testing.T) {
	t.Parallel()

	failures := map[string]http.HandlerFunc{
		"dropped connection": respondRaw(""),
		"http 503":           respondStatus(http.StatusServiceUnavailable),
		"http 429":           respondStatus(http.StatusTooManyRequests),
	}

	for name, failure := range failures {
		for _, messageType := range []MessageType{MessageTypeTransactional, MessageTypeMarketing} {
			t.Run(name+" "+string(messageType), func(t *testing.T) {
				t.Parallel()

				client, bodies := newRetryClient(t, notifyOkBody, failure, failure)

				result, err := notify(client, messageType)
				require.NoError(t, err)
				require.Equal(t, "msg-1", result.MessageId)

				sent := bodies()
				require.Len(t, sent, maxAttempts)
				require.Equal(t, sent[0], sent[1])
				require.Equal(t, sent[0], sent[2])

				transactionId, ok := sent[0]["transaction_id"].(string)
				require.True(t, ok)
				require.NoError(t, uuid.Validate(transactionId))
			})
		}
	}
}

func TestClient_NotifyTransactionId(t *testing.T) {
	t.Parallel()

	client, bodies := newRetryClient(t, notifyOkBody)

	for _, options := range [][]NotifyOption{nil, nil, {WithTransactionId("own-id")}} {
		_, err := notify(client, MessageTypeTransactional, options...)
		require.NoError(t, err)
	}

	sent := bodies()
	require.Len(t, sent, 3)
	require.NotEqual(t, sent[0]["transaction_id"], sent[1]["transaction_id"], "each message has an id of its own")
	require.Equal(t, "own-id", sent[2]["transaction_id"])
}

func TestClient_DeviceMethodsRetry(t *testing.T) {
	t.Parallel()

	calls := map[string]func(Client) error{
		"register": func(client Client) error {
			return client.RegisterDevice(context.Background(), DeviceTypeIOS, "user", "device", "token")
		},
		"unregister": func(client Client) error {
			return client.UnregisterDevice(context.Background(), "device")
		},
	}

	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client, bodies := newRetryClient(t, deviceOkBody, respondRaw(""))

			require.NoError(t, call(client))
			require.Len(t, bodies(), 2)
		})
	}
}

func TestClient_NotifyStopsRetrying(t *testing.T) {
	t.Parallel()

	dropped := respondRaw("")

	tests := []struct {
		name          string
		failures      []http.HandlerFunc
		wantAttempts  int
		wantTemporary bool
	}{
		{name: "attempts are bounded", failures: []http.HandlerFunc{dropped, dropped, dropped, dropped}, wantAttempts: maxAttempts, wantTemporary: true},
		{name: "http 400 is not repeated", failures: []http.HandlerFunc{respondStatus(http.StatusBadRequest)}, wantAttempts: 1},
		{name: "http 401 is not repeated", failures: []http.HandlerFunc{respondStatus(http.StatusUnauthorized)}, wantAttempts: 1},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client, bodies := newRetryClient(t, notifyOkBody, testCase.failures...)

			_, err := notify(client, MessageTypeTransactional)
			require.ErrorIs(t, err, ErrNotify)
			require.Equal(t, testCase.wantTemporary, isTemporary(err), err.Error())
			require.Len(t, bodies(), testCase.wantAttempts)
		})
	}
}

// the server drops the connection while it is idle, the way pushwoosh does between two pushes
func TestClient_NotifySurvivesIdleConnectionClosedByServer(t *testing.T) {
	t.Parallel()

	idle := make(chan net.Conn, 10)

	server := httptest.NewUnstartedServer(respondJson(notifyOkBody))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateIdle {
			idle <- conn
		}
	}
	server.Start()
	t.Cleanup(server.Close)

	client, err := NewClient(NewClientConfig(server.URL, "app", testDeviceApiKey, testServerApiKey, time.Second))
	require.NoError(t, err)

	_, err = notify(client, MessageTypeTransactional)
	require.NoError(t, err)

	require.NoError(t, (<-idle).Close())

	_, err = notify(client, MessageTypeTransactional)
	require.NoError(t, err)
}
