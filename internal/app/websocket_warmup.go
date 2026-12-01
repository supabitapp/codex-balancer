package app

import (
	"crypto/rand"
	"encoding/json"
	"slices"

	"github.com/coder/websocket"
)

// Codex warms a session with a generate:false request, then sends its first
// turn as an increment on that response. The warmup does not carry the turn's
// service tier, so forwarding it would pin the socket before the turn's model
// and tier can choose the account. The relay answers it locally instead and
// expands the increment into a portable full request.
type websocketWarmup struct {
	id    string
	input []json.RawMessage
}

func websocketWarmupRequest(message websocketMessage, event websocketEnvelope) (*websocketWarmup, bool) {
	if event.Generate == nil || *event.Generate || !websocketRequestPortable(event) {
		return nil, false
	}
	var request struct {
		Input []json.RawMessage `json:"input"`
	}
	if json.Unmarshal(message.data, &request) != nil {
		return nil, false
	}
	return &websocketWarmup{id: "resp_warmup_" + rand.Text(), input: request.Input}, true
}

func (w *websocketWarmup) expand(message websocketMessage) (websocketMessage, websocketEnvelope, bool) {
	var event websocketEnvelope
	var fields map[string]json.RawMessage
	var input []json.RawMessage
	if json.Unmarshal(message.data, &fields) != nil || json.Unmarshal(fields["input"], &input) != nil {
		return message, event, false
	}
	delete(fields, "previous_response_id")
	merged, err := encodeUnescapedJSON(append(slices.Clone(w.input), input...))
	if err != nil {
		return message, event, false
	}
	fields["input"] = merged
	data, err := encodeUnescapedJSON(fields)
	if err != nil || json.Unmarshal(data, &event) != nil {
		return message, event, false
	}
	message.data = data
	return message, event, true
}

func (r *responsesWebSocketRelay) answerWarmup(warmup *websocketWarmup) bool {
	r.warmup = warmup
	for _, kind := range []string{"response.created", "response.completed"} {
		data, _ := json.Marshal(map[string]any{"type": kind, "response": map[string]any{"id": warmup.id, "output": []any{}}})
		if err := r.downstream.Write(r.ctx, websocket.MessageText, data); err != nil {
			return false
		}
	}
	r.server.log.Debug("websocket warmup answered locally", "thread", r.thread, "account", r.current.account.id())
	return true
}
