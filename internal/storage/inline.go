package storage

import (
	"bytes"
	"encoding/json"
	"strings"
)

func NeedsBlobStorage(payload []byte) bool {
	if len(payload) > EventPayloadThreshold {
		return true
	}
	if !bytes.Contains(payload, []byte(`\u0000`)) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if value, ok := token.(string); ok && strings.IndexByte(value, 0) >= 0 {
			return true
		}
	}
}
