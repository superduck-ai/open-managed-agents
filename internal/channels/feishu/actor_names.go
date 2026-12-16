package feishu

import (
	"context"
	"slices"
	"strings"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkcontact "github.com/larksuite/oapi-sdk-go/v3/service/contact/v3"
)

type cachedActorName struct {
	name    string
	expires time.Time
}

func (f *Adapter) ActorNames(ctx context.Context, ids []string) map[string]string {
	names := make(map[string]string, len(ids))
	var missing []string
	for _, id := range ids {
		if cached, ok := f.actorNames.Get(id); ok && time.Now().Before(cached.expires) {
			names[id] = cached.name
		} else {
			missing = append(missing, id)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for batch := range slices.Chunk(missing, 10) {
		req := larkcontact.NewBasicBatchUserReqBuilder().
			UserIdType(larkcontact.UserIdTypeOpenId).
			Body(&larkcontact.BasicBatchUserReqBody{UserIds: batch}).Build()
		resp, err := f.Client.Contact.V3.User.BasicBatch(ctx, req)
		if err != nil || !resp.Success() || resp.Data == nil {
			continue
		}
		for _, user := range resp.Data.Users {
			if user == nil {
				continue
			}
			id := larkcore.StringValue(user.UserId)
			name := strings.TrimSpace(larkcore.StringValue(user.Name))
			if name != "" && slices.Contains(batch, id) {
				names[id] = name
				f.actorNames.Add(id, cachedActorName{name: name, expires: time.Now().Add(10 * time.Minute)})
			}
		}
	}
	return names
}
