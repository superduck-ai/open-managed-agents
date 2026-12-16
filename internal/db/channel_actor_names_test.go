package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestChannelActorNameBindings(t *testing.T) {
	q := buildChannelRecordMapperListSessionActors(yourbatis.DialectPostgres, ChannelRecord{}, []string{"a", "b"})
	assertMapperArgumentNames(t, q, []string{"channel.OrganizationUUID", "channel.WorkspaceUUID", "channel.AppID", "sid", "sid", "channel.ExternalID", "channel.ExternalID", "channel.UUID", "channel.ChannelType", "channel.ExternalID", "channel.OrganizationUUID", "channel.WorkspaceUUID", "channel.ChannelType", "channel.AppID"})
	for _, part := range []string{"s.external_id IN ( $4 , $5 )", "b.channel_external_id = $6", "cs.channel_external_id = $7", "ci.channel_uuid = $8 AND ci.channel_type = $9", "ci.session_external_id = s.external_id", "s.metadata->>'channel_id' = $10", "l.app_id = $14 AND l.actor_id = a.actor_id AND l.personal", "i.deleted_at IS NULL"} {
		assertMapperSQLContains(t, q, part)
	}
	update := buildIdentityMapperFillActorName(yourbatis.DialectPostgres, "ws", "uuid", "ou_user", "张三")
	assertMapperArgumentNames(t, update, []string{"name", "workspaceUUID", "identityUUID", "actorID"})
	assertMapperSQLContains(t, update, "workspace_uuid = $2 AND uuid = $3 AND deleted_at IS NULL AND external_subject_id = $4 AND display_name = external_subject_id")
}
