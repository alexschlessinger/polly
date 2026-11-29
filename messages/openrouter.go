package messages

import (
	"bytes"
	"encoding/json"
)

// hasAttributedReplayOrigin reports whether a provider metadata object carries
// explicit replay attribution (endpoint and requested model), in which case
// opaque numbers inside it must preserve exact JSON precision across
// SQLite/JSON round-trips.
func hasAttributedReplayOrigin(meta map[string]any) bool {
	endpoint, _ := meta["endpoint"].(string)
	model, _ := meta["requested_model"].(string)
	return endpoint != "" && model != ""
}

// UnmarshalJSON keeps opaque numbers in attributed provider replay metadata
// exact across SQLite and JSON round-trips. All other message fields, metadata
// namespaces, and unattributed historical data use the usual decoder.
// Marshaling and the stored schema are unchanged.
func (m *ChatMessage) UnmarshalJSON(data []byte) error {
	type plain ChatMessage
	if err := json.Unmarshal(data, (*plain)(m)); err != nil {
		return err
	}
	var exactKeys []string
	for key, value := range m.Metadata {
		meta, ok := value.(map[string]any)
		if ok && hasAttributedReplayOrigin(meta) {
			exactKeys = append(exactKeys, key)
		}
	}
	if len(exactKeys) == 0 {
		return nil
	}
	var envelope struct {
		Metadata map[string]json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	for _, key := range exactKeys {
		raw, present := envelope.Metadata[key]
		if !present {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var exact map[string]any
		if err := decoder.Decode(&exact); err != nil {
			return err
		}
		m.Metadata[key] = exact
	}
	return nil
}
