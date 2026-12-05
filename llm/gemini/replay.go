package gemini

import (
	"encoding/base64"

	"github.com/alexschlessinger/pollytool/messages"
)

// ReplayThoughtSignature restores the signature replayed with an assistant
// tool call. In-process signatures are map[string]string; a JSON session reload
// produces map[string]any. Invalid encodings are not replayed.
func ReplayThoughtSignature(msg messages.ChatMessage, callID string) []byte {
	encoded := rawThoughtSignature(msg, callID)
	if encoded == "" {
		return nil
	}
	signature, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil
	}
	return signature
}

// rawThoughtSignature returns the stored base64 string for callID, or "".
func rawThoughtSignature(msg messages.ChatMessage, callID string) string {
	if msg.Role != messages.MessageRoleAssistant || msg.Metadata == nil {
		return ""
	}
	switch signatures := msg.Metadata[ThoughtSignaturesKey].(type) {
	case map[string]string:
		return signatures[callID]
	case map[string]any:
		encoded, _ := signatures[callID].(string)
		return encoded
	}
	return ""
}

// ReplayThoughtSignatureBytes returns the estimated wire JSON byte size of all
// thought signatures ReplayThoughtSignature would replay for msg, with zero
// allocations in the common compact-base64 case.
func ReplayThoughtSignatureBytes(msg messages.ChatMessage) int {
	if msg.Role != messages.MessageRoleAssistant || len(msg.ToolCalls) == 0 || msg.Metadata == nil {
		return 0
	}
	if _, ok := msg.Metadata[ThoughtSignaturesKey]; !ok {
		return 0
	}
	n := 0
	for _, call := range msg.ToolCalls {
		encoded := rawThoughtSignature(msg, call.ID)
		if encoded == "" {
			continue
		}
		if encLen, ok := validCompactBase64(encoded); ok {
			if encLen > 0 {
				n += encLen + 24
			}
			continue
		}
		if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(decoded) > 0 {
			n += base64.StdEncoding.EncodedLen(len(decoded)) + 24
		}
	}
	return n
}

// validCompactBase64 validates a standard-alphabet, padded base64 string
// containing no CR/LF characters and returns its encoded byte length. Returns
// (_, false) when CR/LF or invalid syntax is present so the caller can fall
// back to base64.StdEncoding.DecodeString.
func validCompactBase64(s string) (int, bool) {
	n := len(s)
	if n == 0 {
		return 0, true
	}
	if n%4 != 0 {
		return 0, false
	}
	pad := 0
	if s[n-1] == '=' {
		pad++
		if s[n-2] == '=' {
			pad++
		}
	}
	end := n - pad
	for i := 0; i < end; i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
			continue
		}
		return 0, false
	}
	// Match StdEncoding: a 4-char quantum with 1 or 2 '=' requires non-empty payload;
	// also verify trailing pad bits are zero so canonical re-encoding matches verbatim.
	if end < 2 {
		return 0, false
	}
	if pad > 0 {
		v := base64CharValue(s[end-1])
		if v < 0 {
			return 0, false
		}
		if pad == 1 && (v&0x03) != 0 {
			return 0, false
		}
		if pad == 2 && (v&0x0f) != 0 {
			return 0, false
		}
	}
	return n, true
}

func base64CharValue(c byte) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case c == '+':
		return 62
	case c == '/':
		return 63
	default:
		return -1
	}
}
