// Package openairt attaches a trusted sideband to an existing GPT-Live
// WebRTC session. Only this connection may send control and tool events.
package openairt

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/coder/websocket"
)

var sessionIDPattern = regexp.MustCompile(`^live_[A-Za-z0-9_-]{1,128}$`)

func ValidSessionID(id string) bool { return sessionIDPattern.MatchString(id) }

type FuncCall struct {
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	// The board-wide job_status call has an optional argument.
	Strict bool `json:"strict"`
}

type Usage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

// Live forwards Responses streaming events. Lifecycle snapshots intentionally
// omit output. Only a finished function_call item contains a complete call.
type ResponseEvent struct {
	Type     string `json:"type"`
	Response struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Usage  Usage  `json:"usage"`
	} `json:"response"`
	Item struct {
		Status string `json:"status"`
		Type   string `json:"type"`
		FuncCall
	} `json:"item"`
}

type ServerEvent struct {
	Type         string        `json:"type"`
	ID           string        `json:"event_id"`
	DelegationID string        `json:"delegation_id"`
	Event        ResponseEvent `json:"event"`
	Delta        string        `json:"delta"`
	Usage        struct {
		Seconds float64 `json:"seconds"`
	} `json:"usage"`
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
	Reason string          `json:"reason"`
	Raw    json.RawMessage `json:"-"`
}

type Client struct{ conn *websocket.Conn }

// DialURL attaches once. Reattaching can replay the previous three seconds,
// including tool requests whose effects may already have happened.
func DialURL(ctx context.Context, apiKey, sessionID, liveWSURL, safetyID string) (*Client, error) {
	if !ValidSessionID(sessionID) {
		return nil, errors.New("invalid Live session ID")
	}
	if liveWSURL == "" {
		liveWSURL = "wss://api.openai.com/v1/live/sessions"
	}
	u, err := url.Parse(liveWSURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "wss" && u.Scheme != "ws") ||
		u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("invalid Live sideband endpoint")
	}
	if u.Scheme == "ws" && u.Hostname() != "localhost" && !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("live sideband requires wss except on loopback")
	}
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+apiKey)
	if safetyID != "" {
		hdr.Set("OpenAI-Safety-Identifier", safetyID)
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, u.JoinPath(sessionID, "attach").String(), &websocket.DialOptions{
		HTTPHeader: hdr,
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	if err != nil {
		return nil, errors.New("live sideband attach failed")
	}
	conn.SetReadLimit(4 << 20)
	return &Client{conn: conn}, nil
}

func (c *Client) Close() { _ = c.conn.CloseNow() }

func decode(data []byte) (ServerEvent, error) {
	var header struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &header); err != nil || header.Type == "" {
		return ServerEvent{}, errors.New("invalid Live event")
	}
	// The trusted channel reflects raw microphone and speaker audio, including
	// silence. Do not copy it into the desk, event bus, transcripts or logs.
	switch header.Type {
	case "session.input_audio.append", "session.output_audio.delta":
		return ServerEvent{}, nil
	}
	ev := ServerEvent{Raw: data}
	if err := json.Unmarshal(data, &ev); err != nil {
		return ServerEvent{}, errors.New("invalid Live payload")
	}
	return ev, nil
}

func (c *Client) Read(ctx context.Context) (ServerEvent, error) {
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			return ServerEvent{}, errors.New("live sideband disconnected")
		}
		ev, err := decode(data)
		if err != nil || ev.Type != "" {
			return ev, err
		}
	}
}

func (c *Client) Send(ctx context.Context, msg any) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.conn.Write(ctx, websocket.MessageText, data); err != nil {
		return errors.New("live sideband write failed")
	}
	return nil
}
