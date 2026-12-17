package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type failingPreparationStore struct {
	*fakeRuntimeStore
	failAt   int
	advances int
}

func (s *failingPreparationStore) AdvanceChannelInput(ctx context.Context, scope db.ChannelInputScope, inputUUID, owner string, change db.ChannelInputAdvance) (db.ChannelInput, error) {
	s.advances++
	if s.advances == s.failAt {
		return db.ChannelInput{}, errors.New("回执落库失败")
	}
	return s.fakeRuntimeStore.AdvanceChannelInput(ctx, scope, inputUUID, owner, change)
}

func TestAttachmentPreparationUsesNativePathAfterLostReceipt(t *testing.T) {
	for _, failure := range []string{"rejected", "lost_reply", "checkpoint"} {
		t.Run(failure, func(t *testing.T) {
			files := &filesServer{}
			server := httptest.NewServer(files.handler(t))
			defer server.Close()
			base := &fakeRuntimeStore{}
			worker, _ := testWorker(t, base, server.URL)
			if failure == "checkpoint" {
				worker.supervisor.store = &failingPreparationStore{fakeRuntimeStore: base, failAt: 2}
			}
			calls := 0
			worker.supervisor.putAttachment = func(ctx context.Context, key, session, path, media string, body io.Reader) (db.FileRecord, error) {
				calls++
				if calls == 2 && failure == "rejected" {
					return db.FileRecord{}, errors.New("原生存储拒绝")
				}
				file, err := files.putAttachment(ctx, key, session, path, media, body)
				if calls == 2 && failure == "lost_reply" {
					return db.FileRecord{}, errors.New("写入成功但回执丢失")
				}
				return file, err
			}
			row := db.ChannelInput{UUID: "input", State: "prepared", LeaseOwner: worker.deliveryOwner, LeaseUntil: time.Now().Add(time.Hour)}
			base.inputs = map[string]db.ChannelInput{row.UUID: row}
			worker.adapter = &attachmentBatchAdapter{channelAdapter: worker.adapter, data: []byte("完整附件")}
			msg := &channelMessage{MessageID: "message", Content: "完整读取", Input: &row, Resources: []channelAttachment{
				{Type: "file", FileKey: "first", FileName: "same.csv"}, {Type: "file", FileKey: "second", FileName: "same.csv"},
			}}
			content, _, err := worker.inputContent(t.Context(), "key", "sesn_1", msg)
			if err == nil || content != nil {
				t.Fatalf("失败不能提交部分内容: %v %v", content, err)
			}
			persisted := base.inputs[row.UUID]
			msg.Input = &persisted
			content, mounted, err := worker.inputContent(t.Context(), "key", "sesn_1", msg)
			if err != nil || len(content) != 2 || len(mounted) != 2 || files.writes != 2 {
				t.Fatalf("恢复应复用原生稳定路径: writes=%d mounted=%v err=%v", files.writes, mounted, err)
			}
			if files.mountPaths[0] == files.mountPaths[1] {
				t.Fatal("同名附件覆盖")
			}
			persisted = base.inputs[row.UUID]
			msg.Input = &persisted
			if _, _, err := worker.inputContent(t.Context(), "key", "sesn_1", msg); err != nil || files.writes != 2 {
				t.Fatal("完整准备内容被重复写入")
			}
		})
	}
}

func TestLegacyAttachmentReceiptDoesNotRepeatUnknownUpload(t *testing.T) {
	worker, _ := testWorker(t, &fakeRuntimeStore{}, "http://unused")
	for _, receipt := range []channelAttachmentReceipt{{Uploading: true}, {Mounting: true}} {
		prepared, _ := json.Marshal(channelPreparedInput{Preparing: true, Attachments: []channelAttachmentReceipt{receipt}})
		msg := &channelMessage{MessageID: "message", Input: &db.ChannelInput{PreparedContent: string(prepared)}, Resources: []channelAttachment{{Type: "file", FileKey: "first"}}}
		worker.adapter = &attachmentBatchAdapter{channelAdapter: worker.adapter, data: []byte("data")}
		if content, _, err := worker.inputContent(t.Context(), "key", "sesn_1", msg); err == nil || content != nil {
			t.Fatal("旧未知回执不能盲目重放")
		}
	}
}

func TestLegacyConfirmedUploadContinuesThroughNativeAttachment(t *testing.T) {
	worker, _ := testWorker(t, &fakeRuntimeStore{}, "http://unused")
	worker.adapter = &attachmentBatchAdapter{channelAdapter: worker.adapter, data: []byte("data")}
	writes := 0
	worker.supervisor.putAttachment = func(_ context.Context, _, _, _, _ string, body io.Reader) (db.FileRecord, error) {
		writes++
		data, err := io.ReadAll(body)
		if string(data) != "data" {
			t.Fatal("旧附件内容改变")
		}
		return db.FileRecord{ExternalID: "native-file"}, err
	}
	prepared := channelPreparedInput{Preparing: true, Attachments: []channelAttachmentReceipt{{File: omaFile{ID: "confirmed-old-file"}}}}
	msg := &channelMessage{MessageID: "legacy-message", Resources: []channelAttachment{{Type: "file", FileKey: "first", FileName: "data.bin"}}}
	content, mounted, err := worker.messageContent(t.Context(), "key", "sesn_1", msg, "", &prepared)
	if err != nil || writes != 1 || len(content) != 1 || len(mounted) != 1 {
		t.Fatalf("已确认上传不应按未知结果阻断: writes=%d err=%v", writes, err)
	}
}

func TestRejectedAttachmentEndsChannelInput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resource channelAttachment
		recalled bool
	}{
		{"语音", channelAttachment{Type: "audio", FileKey: "voice"}, false},
		{"视频", channelAttachment{Type: "video", FileKey: "movie"}, false},
		{"撤回后回复失败", channelAttachment{Type: "audio", FileKey: "recalled"}, true},
		{"附件缺少标识", channelAttachment{Type: "file"}, false},
		{"不支持的图片", channelAttachment{Type: "image", FileKey: "bad"}, false},
		{"文件超过限制", channelAttachment{Type: "file", FileKey: "large"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			server, _, requests := omaTestServer(t, 0)
			store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
			worker, channel := testWorker(t, store, server.URL)
			worker.adapter.(*feishuChannel).Config.FileMaxBytes = 4
			attachFeishuStub(t, worker).attachment = []byte("invalid")
			if tc.recalled {
				channel.sendErr = errors.New("原消息已撤回")
			}
			msg := &channelMessage{MessageID: "bad", MessageIDs: []string{"bad"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "原始正文", Resources: []channelAttachment{tc.resource}}
			if err := worker.receiveChannelMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			waitForScope(t, worker, "chat:oc_1")
			channel.sendErr = nil
			for range 2 {
				expireAttachmentInput(worker, store, msg.MessageID)
				worker.restoreInputs(ctx)
				waitForScope(t, worker, "chat:oc_1")
			}
			if err := worker.receiveChannelMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			waitForScope(t, worker, "chat:oc_1")
			store.mu.Lock()
			final := store.inputs[store.inputKeys[inputStoreKey(worker.inputScope(), msg.MessageID)]]
			store.mu.Unlock()
			replies := channel.text()
			if final.State != "handed_off" || final.PreparedContent != "" || final.LeaseOwner != "" || strings.Contains(final.Payload, `"resources"`) || strings.Contains(final.Payload, `"content"`) {
				t.Fatalf("拒绝附件后未结束或未清理输入，状态 %s，提示 %d 次", final.State, len(replies))
			}
			want := 1
			if tc.recalled {
				want = 0
			}
			if len(replies) != want || want == 1 && !strings.Contains(replies[0], "附件准备失败") || len(requests.snapshot()) != 0 {
				t.Fatalf("拒绝附件后重复提示或提交了部分消息: %v", replies)
			}
		})
	}
}

func TestRecoverPreviouslyRejectedAttachment(t *testing.T) {
	ctx := t.Context()
	server, creates, requests := omaTestServer(t, 0)
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, channel := testWorker(t, store, server.URL)
	msg := &channelMessage{MessageID: "old", MessageIDs: []string{"old"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Resources: []channelAttachment{{Type: "audio", FileKey: "voice"}}}
	payload, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	row, _, err := store.ReceiveChannelInput(ctx, worker.inputScope(), db.ChannelInput{MessageID: msg.MessageID, ScopeKey: "chat:oc_1", Payload: string(payload), SessionExternalID: "sesn_1", PreparedContent: `{"preparing":true}`})
	if err != nil {
		t.Fatal(err)
	}
	row.State = "prepared"
	row.LeaseOwner = "old-worker"
	row.LeaseUntil = time.Now().Add(-time.Second)
	store.inputs[row.UUID] = row
	msg.Input = &row
	worker.deliver(worker.startReplyTask(ctx, row.ScopeKey, row.SessionExternalID), msg, "key")
	if len(channel.text()) != 0 {
		t.Fatal("无法结束输入时不应抢先发送提示")
	}
	for range 2 {
		worker.restoreInputs(ctx)
		waitForScope(t, worker, row.ScopeKey)
	}
	store.mu.Lock()
	final := store.inputs[row.UUID]
	store.mu.Unlock()
	if final.State != "handed_off" || len(channel.text()) != 1 || creates.Load() != 0 || len(requests.snapshot()) != 0 {
		t.Fatalf("存量输入未结束或重复提交: %s %v", final.State, channel.text())
	}
}

func TestTemporaryAttachmentFailureRemainsRecoverable(t *testing.T) {
	ctx := t.Context()
	server, _, requests := omaTestServer(t, 0)
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, server.URL)
	worker.adapter = &attachmentBatchAdapter{channelAdapter: worker.adapter, fail: "download"}
	msg := &channelMessage{MessageID: "retry", MessageIDs: []string{"retry"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Resources: []channelAttachment{{Type: "file", FileKey: "second"}}}
	if err := worker.receiveChannelMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	waitForScope(t, worker, "chat:oc_1")
	row := expireAttachmentInput(worker, store, msg.MessageID)
	rows, err := store.ListRecoverableChannelInputs(ctx, worker.inputScope())
	if err != nil || len(rows) != 1 || rows[0].UUID != row.UUID || row.State != "prepared" || !strings.Contains(row.Payload, "second") || len(requests.snapshot()) != 0 {
		t.Fatalf("下载中断应保留可重试的原消息: %s %v", row.State, err)
	}
}

func expireAttachmentInput(w *channelWorker, store *fakeRuntimeStore, messageID string) db.ChannelInput {
	store.mu.Lock()
	defer store.mu.Unlock()
	id := store.inputKeys[inputStoreKey(w.inputScope(), messageID)]
	row := store.inputs[id]
	row.LeaseOwner = ""
	row.LeaseUntil = time.Now().Add(-time.Second)
	store.inputs[id] = row
	return row
}
