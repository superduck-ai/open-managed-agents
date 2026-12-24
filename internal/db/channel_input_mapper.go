package db

import "context"

//go:generate go tool sqlmapgen -dir $PWD -mapper ChannelInputMapper -sql ./channel_input_mapper.xml -out ./channel_input_mapper.sqlmap.gen.go -dialect postgres

type ChannelInputMapper interface {
	OAuthOrigin(ctx context.Context, scope ChannelInputScope, scopeKey, sessionID string) (ChannelInput, bool, error)
	HasOAuthTurn(ctx context.Context, scope ChannelInputScope, scopeKey, messageID string) (bool, error)
	LockScope(ctx context.Context, lockKey string) (bool, error)
	Insert(ctx context.Context, scope ChannelInputScope, input ChannelInput, lockKey string) (ChannelInput, bool, error)
	ListActorUnionIDs(ctx context.Context, scope ChannelInputScope, actorIDs []string) ([]ChannelActorUnionID, error)
	FindDirectChat(ctx context.Context, scope ChannelInputScope, channelID, actorID string) (string, error)
	Claim(ctx context.Context, scope ChannelInputScope, inputUUID, owner string) (ChannelInput, bool, error)
	ListRecoverable(ctx context.Context, scope ChannelInputScope) ([]ChannelInput, error)
	HoldOAuth(ctx context.Context, scope ChannelInputScope, inputUUID, owner, patch string) (int64, error)
	PairingInput(ctx context.Context, scope ChannelInputScope, inputUUID string) (ChannelInput, bool, error)
	HasPairingWait(ctx context.Context, scope ChannelInputScope, input ChannelPairingResume) (bool, error)
	ResumeAfterPairing(ctx context.Context, scope ChannelInputScope, input ChannelPairingResume) (string, bool, error)
	ResumeOAuthWaiters(ctx context.Context, scope ChannelInputScope, input ChannelPairingResume, chatID, provider string) ([]ChannelInput, error)
	LockSources(ctx context.Context, scope ChannelInputScope, owner string, batch ChannelInputBatch) ([]ChannelInput, error)
	GroupSources(ctx context.Context, scope ChannelInputScope, owner, anchorUUID string, batch ChannelInputBatch) error
	Prepare(ctx context.Context, scope ChannelInputScope, inputUUID, owner string, batch ChannelInputBatch) (ChannelInput, bool, error)
	Advance(ctx context.Context, scope ChannelInputScope, inputUUID, owner string, change ChannelInputAdvance) (ChannelInput, bool, error)
	Complete(ctx context.Context, scope ChannelInputScope, inputUUID, owner string) (string, bool, error)
	Release(ctx context.Context, scope ChannelInputScope, inputUUID, owner string) error
	Renew(ctx context.Context, scope ChannelInputScope, owner string) error
}
