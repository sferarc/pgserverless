package pgserverless

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sferarc/pgserverless/pgfake"
)

type connLimitHarness struct {
	*httptest.Server
	handler http.Handler
}

func connLimitServer(t *testing.T, pg *pgfake.PG, limit int, opts ...HTTPOption) *connLimitHarness {
	t.Helper()
	static := StaticHTTPUpstream(pg.Addr())
	opts = append([]HTTPOption{WithHTTPConnectionLimit(limit), WithHTTPWebSocketAdmission(func(*http.Request) (Upstream, error) {
		return Upstream{Addr: pg.Addr(), InsecureSkipVerify: true}, nil
	})}, opts...)
	h := NewHTTPHandler(func(r *http.Request) (Upstream, error) {
		up, err := static(r)
		up.InsecureSkipVerify = true
		return up, err
	}, opts...)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &connLimitHarness{Server: srv, handler: h}
}

// postSQL runs POST /sql against the handler directly, because a client that gives up also ends the request the 503 answers.
func postSQL(t *testing.T, srv *connLimitHarness, wait time.Duration) (int, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/sql", strings.NewReader(`{"query":"SELECT 1"}`))
	req.Header.Set("Neon-Connection-String", "postgresql://u:p@"+conformanceHost+"/db")
	rec := httptest.NewRecorder()
	srv.handler.ServeHTTP(rec, req)
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	return rec.Code, body
}

func openTunnel(t *testing.T, srv *connLimitHarness) *websocket.Conn {
	t.Helper()
	ws, _, _ := openLimitedTunnelSession(t, srv)
	return ws
}

// openLimitedTunnelSession runs a startup through a new tunnel and returns the session with the key the upstream issued.
func openLimitedTunnelSession(t *testing.T, srv *connLimitHarness) (*websocket.Conn, *pgproto3.Frontend, *pgproto3.BackendKeyData) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wsTestTimeout)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+WebSocketPath, &websocket.DialOptions{Subprotocols: []string{wsSubprotocol}})
	require.NoError(t, err)
	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	_, err = conn.Write(startupBytes(t))
	require.NoError(t, err)
	fe := pgproto3.NewFrontend(conn, conn)
	var key *pgproto3.BackendKeyData
	for {
		msg, err := fe.Receive()
		require.NoError(t, err)
		if k, ok := msg.(*pgproto3.BackendKeyData); ok {
			key = &pgproto3.BackendKeyData{ProcessID: k.ProcessID, SecretKey: bytes.Clone(k.SecretKey)}
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			return ws, fe, key
		}
	}
}

// requireTunnelRefused sends a startup through a new tunnel and checks it is refused as PostgreSQL refuses one past max_connections.
func requireTunnelRefused(t *testing.T, srv *connLimitHarness) {
	t.Helper()
	ctx, ws, conn := dialWS(t, srv.Server)
	_, err := conn.Write(startupBytes(t))
	require.NoError(t, err)
	errResp, err := readDialFailure(t, ctx, ws)
	assert.Equal(t, "FATAL", errResp.Severity)
	assert.Equal(t, "53300", errResp.Code)
	assert.Equal(t, "too many connections", errResp.Message)
	assert.Equal(t, websocket.StatusTryAgainLater, websocket.CloseStatus(err))
}

func TestConnectionLimitRefusesPastTheCeilingAndReusesASlot(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT 1", pgfake.Result{Cols: []pgfake.Col{{Name: "n", TypeOID: oidInt4}}, Rows: [][]any{{int32(1)}}, Tag: "SELECT 1"})
	srv := connLimitServer(t, pg, 1)

	status, _ := postSQL(t, srv, 5*time.Second)
	require.Equal(t, http.StatusOK, status, "a free slot serves the query")

	tunnel := openTunnel(t, srv)
	t.Cleanup(func() { tunnel.CloseNow() })

	status, body := postSQL(t, srv, 300*time.Millisecond)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, "53300", body["code"])
	assert.Equal(t, "too many connections", body["message"])

	requireTunnelRefused(t, srv)

	require.NoError(t, tunnel.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool {
		status, _ := postSQL(t, srv, 200*time.Millisecond)
		return status == http.StatusOK
	}, 5*time.Second, 50*time.Millisecond, "closing the tunnel frees its slot")
}

func TestConnectionLimitZeroIsUnlimited(t *testing.T) {
	pg := pgfake.New(t)
	srv := connLimitServer(t, pg, 0)
	first := openTunnel(t, srv)
	defer first.CloseNow()
	second := openTunnel(t, srv)
	defer second.CloseNow()
}

// firstWriteSignal closes wrote when the handler first writes to the client; Unwrap lets http.ResponseController reach the connection.
type firstWriteSignal struct {
	http.ResponseWriter
	once  sync.Once
	wrote chan struct{}
}

func (w *firstWriteSignal) WriteHeader(status int) {
	w.once.Do(func() { close(w.wrote) })
	w.ResponseWriter.WriteHeader(status)
}

func (w *firstWriteSignal) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.wrote) })
	return w.ResponseWriter.Write(b)
}

func (w *firstWriteSignal) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestConnectionLimitFreesTheSlotBeforeAStalledReaderTakesTheResponse(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT big", bigResult())
	pg.SetResult("SELECT 1", oneInt(1))
	// A write deadline far past the wait below, so only an early release lets the next query in.
	srv := connLimitServer(t, pg, 1, func(h *httpHandler) { h.writeTimeout = time.Minute })

	wrote := make(chan struct{})
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.handler.ServeHTTP(&firstWriteSignal{ResponseWriter: w, wrote: wrote}, r)
	}))
	t.Cleanup(stalled.Close)

	conn, err := net.Dial("tcp", strings.TrimPrefix(stalled.URL, "http://"))
	require.NoError(t, err)
	defer conn.Close()
	if tcp, ok := conn.(*net.TCPConn); ok {
		require.NoError(t, tcp.SetReadBuffer(4<<10))
	}
	body := `{"query":"SELECT big"}`
	_, err = io.WriteString(conn, "POST /sql HTTP/1.1\r\n"+
		"Host: "+conformanceHost+"\r\n"+
		"Neon-Connection-String: postgresql://u:p@"+conformanceHost+"/db\r\n"+
		"Content-Type: application/json\r\n"+
		"Content-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
	require.NoError(t, err)

	select {
	case <-wrote:
	case <-time.After(handlerReturnTimeout):
		t.Fatal("the stalled request never started its response")
	}
	status, got := postSQL(t, srv, 5*time.Second)
	assert.Equal(t, http.StatusOK, status, "a reader that stopped reading still holds the only slot: %v", got)
}

func TestConnectionLimitStillDeliversACancelWhenFull(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT pg_sleep(60)", pgfake.Result{WaitForCancel: true})
	srv := connLimitServer(t, pg, 1)

	ws, fe, key := openLimitedTunnelSession(t, srv)
	t.Cleanup(func() { ws.CloseNow() })
	require.NotNil(t, key, "the upstream issued no BackendKeyData")
	fe.Send(&pgproto3.Query{String: "SELECT pg_sleep(60)"})
	require.NoError(t, fe.Flush())

	requireTunnelRefused(t, srv)

	_, _, cancelConn := dialWS(t, srv.Server)
	b, err := (&pgproto3.CancelRequest{ProcessID: key.ProcessID, SecretKey: key.SecretKey}).Encode(nil)
	require.NoError(t, err)
	_, err = cancelConn.Write(b)
	require.NoError(t, err)
	rest, _ := io.ReadAll(cancelConn)
	assert.Empty(t, rest, "a cancel needs no slot, so it gets no FATAL")

	var pgErr *pgproto3.ErrorResponse
	for {
		msg, err := fe.Receive()
		require.NoError(t, err)
		if e, ok := msg.(*pgproto3.ErrorResponse); ok {
			pgErr = e
		}
		if _, ok := msg.(*pgproto3.ReadyForQuery); ok {
			break
		}
	}
	require.NotNil(t, pgErr, "the statement was not cancelled")
	assert.Equal(t, "57014", pgErr.Code)
	assert.Equal(t, 1, pg.CancelRequests())
}

func TestConnectionLimitTunnelWaitingForStartupHoldsNoSlot(t *testing.T) {
	pg := pgfake.New(t)
	pg.SetResult("SELECT 1", oneInt(1))
	srv := connLimitServer(t, pg, 1)

	dialWS(t, srv.Server)

	status, body := postSQL(t, srv, 5*time.Second)
	assert.Equal(t, http.StatusOK, status, "a tunnel that has not sent its startup took the only slot: %v", body)
}
