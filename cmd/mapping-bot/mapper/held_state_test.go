package mapper

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/hasura/go-graphql-client"
)

// heldState is the contract's state as a node gives it (hex values by key); down = no answer.
type heldState struct {
	kv   map[string]string
	down bool
}

func (s *heldState) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.down {
		return nil, errors.New("connection refused")
	}
	var req struct {
		Variables struct {
			Keys []string `json:"keys"`
		} `json:"variables"`
	}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &req)
	out := map[string]any{}
	for _, k := range req.Variables.Keys {
		out[k] = nil
		if v, ok := s.kv[k]; ok {
			out[k] = v
		}
	}
	b, _ := json.Marshal(map[string]any{"data": map[string]any{"getStateByKeys": out}})
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func serveState(bot *Bot, kv map[string]string) *heldState {
	s := &heldState{kv: kv}
	bot.GqlClient = graphql.NewClient("http://node.example", &http.Client{Transport: s})
	return s
}
