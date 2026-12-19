package db

import (
	"encoding/json"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func encodeHarnessToolMedia(media []sessioncontract.HarnessToolMedia) (*string, error) {
	if len(media) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(media)
	if err != nil {
		return nil, err
	}
	encoded := string(raw)
	return &encoded, nil
}

func decodeHarnessToolMedia(raw *string) []sessioncontract.HarnessToolMedia {
	if raw == nil || *raw == "" {
		return nil
	}
	var media []sessioncontract.HarnessToolMedia
	if json.Unmarshal([]byte(*raw), &media) != nil || len(media) == 0 {
		return nil
	}
	return media
}

func EncodeHarnessConversationMessage(message harness.Message) (string, error) {
	return encodeHarnessMessage(message)
}

func DecodeHarnessConversationMessage(raw string) (harness.Message, error) {
	return decodeHarnessMessageBytes([]byte(raw))
}

func DecodeHarnessConversationMessageBytes(raw []byte) (harness.Message, error) {
	return decodeHarnessMessageBytes(raw)
}

func encodeHarnessMessage(message harness.Message) (string, error) {
	return persistence.JSONMessageCodec{}.EncodeMessage(message)
}

func decodeHarnessMessage(raw string) (harness.Message, error) {
	return decodeHarnessMessageBytes([]byte(raw))
}

func decodeHarnessMessageBytes(raw []byte) (harness.Message, error) {
	return persistence.JSONMessageCodec{}.DecodeMessage(raw)
}

func encodeHarnessEntryPayload(kind harness.EntryKind, entry harness.SequencedEntry) (string, error) {
	entry.Kind = kind
	return persistence.EncodeEntryPayload(persistence.JSONMessageCodec{}, entry)
}

func decodeHarnessEntryRow(row harnessSequencedEntryRow) (harness.SequencedEntry, error) {
	entry, err := persistence.DecodeEntryPayload(persistence.JSONMessageCodec{}, harness.EntryKind(row.EntryKind), []byte(row.EntryData))
	if err != nil {
		return harness.SequencedEntry{}, err
	}
	entry.Seq = row.EntrySeq
	entry.ID = row.EntryID
	if row.TurnUUID != nil {
		entry.TurnUUID = *row.TurnUUID
	}
	if !row.CreatedAt.IsZero() {
		entry.TimeMs = row.CreatedAt.UnixMilli()
	}
	return entry, nil
}
