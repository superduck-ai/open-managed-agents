package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestChannelPairingApprovalMapper(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{rowsAffected: 1})
	err := NewChannelRecordMapper(executor).InsertPairing(t.Context(), insertChannelPairingParams{
		ExternalID: "chpr_test", ChannelExternalID: "chnl_test", Kind: "chat", Target: "room", DisplayName: "room", Status: "approved",
	})
	if err != nil {
		t.Fatal(err)
	}
	assertMapperBuilderContract(t, mapperBuilderContract{statement: executor.statement, bound: executor.bound,
		wantID: "ChannelRecordMapper.InsertPairing", wantKind: yourbatis.StatementInsert,
		wantArgumentNames: []string{"params.ExternalID", "params.ChannelExternalID", "params.Kind", "params.Target", "params.DisplayName", "params.Status"},
		wantSQLFragments:  []string{"ON CONFLICT (channel_external_id, kind, target)", "status = excluded.status", "WHERE channel_access_pairings.status = 'pending' AND excluded.status = 'approved'"}})
}
