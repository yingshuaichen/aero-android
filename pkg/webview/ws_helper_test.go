package webview

import (
	"context"
	"net/http"

	"github.com/coder/websocket"
)

type testCDPWS struct {
	conn *websocket.Conn
}

func dialAcceptCDPWS(w http.ResponseWriter, r *http.Request) (*testCDPWS, error) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, err
	}
	return &testCDPWS{conn: c}, nil
}

func (t *testCDPWS) writeText(ctx context.Context, s string) error {
	return t.conn.Write(ctx, websocket.MessageText, []byte(s))
}

func (t *testCDPWS) readText(ctx context.Context) (string, error) {
	_, b, err := t.conn.Read(ctx)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (t *testCDPWS) CloseNow() {
	_ = t.conn.CloseNow()
}
