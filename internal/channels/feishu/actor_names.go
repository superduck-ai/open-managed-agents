package feishu

import (
	"context"
	"slices"
	"strings"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkcontact "github.com/larksuite/oapi-sdk-go/v3/service/contact/v3"
)

type cachedActorName struct {
	name    string
	expires time.Time
}

type directory struct {
	client *lark.Client
	names  *lru.Cache[string, cachedActorName]
}

func NewActorNameResolver(appID, secret string) func(context.Context, []string) map[string]string {
	if appID == "" || secret == "" {
		return nil
	}
	names, err := lru.New[string, cachedActorName](1024)
	if err != nil {
		return nil
	}
	d := &directory{client: lark.NewClient(appID, secret, lark.WithLogLevel(larkcore.LogLevelError)), names: names}
	return d.actorNames
}

func (d *directory) actorNames(ctx context.Context, ids []string) map[string]string {
	names := make(map[string]string, len(ids))
	var missing []string
	for _, id := range ids {
		if cached, ok := d.names.Get(id); ok && time.Now().Before(cached.expires) {
			names[id] = cached.name
		} else {
			missing = append(missing, id)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for batch := range slices.Chunk(missing, 10) {
		req := larkcontact.NewBasicBatchUserReqBuilder().
			UserIdType(larkcontact.UserIdTypeUnionId).
			Body(&larkcontact.BasicBatchUserReqBody{UserIds: batch}).Build()
		resp, err := d.client.Contact.V3.User.BasicBatch(ctx, req)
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
				d.names.Add(id, cachedActorName{name: name, expires: time.Now().Add(10 * time.Minute)})
			}
		}
	}
	return names
}
