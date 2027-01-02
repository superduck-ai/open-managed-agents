package channels

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestInputRecoveryDistinguishesUserCancellationFromShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "用户停止不应复活", true: "服务停止保留原输入"}[shutdown], func(t *testing.T) {
			server, _, requests := omaTestServer(t, 0)
			store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
			worker, _ := testWorker(t, store, server.URL)
			root, stop := context.WithCancel(t.Context())
			defer stop()
			worker.ctx = root
			msg := &channelMessage{MessageID: "cancelled", MessageIDs: []string{"cancelled"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "尚未提交"}
			payload, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			row, _, err := store.ReceiveChannelInput(t.Context(), worker.inputScope(), db.ChannelInput{MessageID: msg.MessageID, ScopeKey: "chat:oc_1", Payload: string(payload)})
			if err != nil {
				t.Fatal(err)
			}
			if _, found, err := store.ClaimChannelInput(t.Context(), worker.inputScope(), row.UUID, worker.deliveryOwner); err != nil || !found {
				t.Fatalf("未认领输入: %v %v", found, err)
			}
			row, err = store.PrepareChannelInputBatch(t.Context(), worker.inputScope(), worker.deliveryOwner, db.ChannelInputBatch{MessageIDs: msg.MessageIDs, ScopeKey: "chat:oc_1", Payload: string(payload)})
			if err != nil {
				t.Fatal(err)
			}
			msg.Input = &row
			task := worker.startReplyTask(root, "chat:oc_1", "sesn_1")
			if shutdown {
				stop()
			} else {
				task.cancel()
			}
			worker.deliver(task, msg, "key")
			want := "handed_off"
			if shutdown {
				want = "prepared"
			}
			store.mu.Lock()
			state := store.inputs[row.UUID].State
			store.mu.Unlock()
			if state != want || len(requests.snapshot()) != 0 {
				t.Fatalf("取消语义错误: state=%s want=%s requests=%v", state, want, requests.snapshot())
			}
		})
	}
}

func TestChannelInputRecoveryAtHandoffBoundaries(t *testing.T) {
	for _, phase := range []string{"received", "buffering", "prepared", "content", "accepted", "switched", "unbound"} {
		t.Run(phase, func(t *testing.T) {
			server, creates, requests := omaTestServer(t, 0)
			store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
			worker, _ := testWorker(t, store, server.URL)
			msg := &channelMessage{MessageID: "source", MessageIDs: []string{"source"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "原始待交接输入"}
			payload, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			row, _, err := store.ReceiveChannelInput(t.Context(), worker.inputScope(), db.ChannelInput{MessageID: msg.MessageID, ScopeKey: "chat:oc_1", Payload: string(payload)})
			if err != nil {
				t.Fatal(err)
			}
			if phase != "received" {
				if _, ok, err := store.ClaimChannelInput(t.Context(), worker.inputScope(), row.UUID, "departed"); err != nil || !ok {
					t.Fatalf("原实例未认领: %v %v", ok, err)
				}
			}
			if phase != "received" && phase != "buffering" {
				if _, err := store.PrepareChannelInputBatch(t.Context(), worker.inputScope(), "departed", db.ChannelInputBatch{MessageIDs: msg.MessageIDs, ScopeKey: "chat:oc_1", Payload: string(payload)}); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "content" || phase == "accepted" || phase == "switched" || phase == "unbound" {
				change := db.ChannelInputAdvance{State: "prepared", SessionExternalID: "sesn_1", PreparedContent: `{"content":[{"type":"text","text":"已准备的原始内容"}],"skipped":[],"mounted":{}}`}
				if phase == "accepted" {
					change.State, change.InputEventID, change.PreparedContent = "accepted", "evt_user_1", ""
				}
				if _, err := store.AdvanceChannelInput(t.Context(), worker.inputScope(), row.UUID, "departed", change); err != nil {
					t.Fatal(err)
				}
			}
			store.mu.Lock()
			switch phase {
			case "switched":
				store.bindings["chat:oc_1"] = "sesn_new"
			case "unbound":
				delete(store.bindings, "chat:oc_1")
			}
			pending := store.inputs[row.UUID]
			pending.LeaseUntil = time.Now().Add(-time.Second)
			store.inputs[row.UUID] = pending
			store.mu.Unlock()
			worker.restoreInputs(t.Context())
			worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
			waitForScope(t, worker, "chat:oc_1")
			want := 1
			if phase == "accepted" || phase == "switched" || phase == "unbound" {
				want = 0
			}
			if len(requests.snapshot()) != want || creates.Load() != 0 {
				t.Fatalf("恢复重复提交或替换了会话: requests=%v creates=%d", requests.snapshot(), creates.Load())
			}
			if phase == "content" && !strings.Contains(requests.snapshot()[0], "已准备的原始内容") {
				t.Fatalf("恢复没有复用已准备内容: %v", requests.snapshot())
			}
			store.mu.Lock()
			final := store.inputs[row.UUID]
			store.mu.Unlock()
			if final.State != "handed_off" || strings.Contains(final.Payload, `"content"`) || final.PreparedContent != "" {
				t.Fatalf("交接后未清理临时正文: %+v", final)
			}
		})
	}
}

func TestChannelInputDuplicateDoesNotReenterBatch(t *testing.T) {
	server, _, requests := omaTestServer(t, 0)
	store := &fakeRuntimeStore{}
	worker, _ := testWorker(t, store, server.URL)
	for range 3 {
		if err := worker.receiveChannelMessage(t.Context(), &channelMessage{MessageID: "same", ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "同一条原消息"}); err != nil {
			t.Fatal(err)
		}
	}
	worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
	waitForScope(t, worker, "chat:oc_1")
	if len(requests.snapshot()) != 1 || strings.Count(requests.snapshot()[0], "同一条原消息") != 1 {
		t.Fatalf("重复回调进入了同一批次: %v", requests.snapshot())
	}
}

func TestFirstNewSessionMenuReplayDoesNotResetLaterChat(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sendErr error
	}{
		{name: "提示失败后恢复", sendErr: errors.New("飞书暂时无法发送")},
		{name: "提示成功后重投"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _, requests := omaTestServer(t, 0)
			store := &fakeRuntimeStore{directChats: map[string]string{}}
			worker, channel := testWorker(t, store, server.URL)
			channel.sendErr = tc.sendErr
			ctx := t.Context()
			if err := worker.receiveNewSessionMenu(ctx, "first_click", "ou_actor"); !errors.Is(err, tc.sendErr) {
				t.Fatalf("首次菜单提示返回错误不符: %v", err)
			}
			channel.sendErr = nil
			store.directChats["ou_actor"] = "oc_private"
			if err := store.SetChannelSessionBinding(ctx, "chnl_1", "chat:oc_private", "sesn_1", "", 0); err != nil {
				t.Fatal(err)
			}
			if err := worker.receiveNewSessionMenu(ctx, "first_click", "ou_actor"); err != nil {
				t.Fatal(err)
			}
			waitForScope(t, worker, "chat:oc_private")
			if store.binding("chat:oc_private") != "sesn_1" || len(requests.snapshot()) != 0 {
				t.Fatal("首次菜单点击重投后误重置了随后建立的会话")
			}
			if tc.sendErr != nil {
				store.mu.Lock()
				id := store.inputKeys[inputStoreKey(worker.inputScope(), "menu:first_click")]
				row := store.inputs[id]
				row.LeaseUntil = time.Now().Add(-time.Second)
				store.inputs[id] = row
				store.mu.Unlock()
				worker.restoreInputs(ctx)
			}
			if got := channel.sentInputs(); len(got) != 1 || got[0].ChatID != "" || got[0].UserID != "ou_actor" || got[0].Text != "发送一条消息即可开始新会话。" {
				t.Fatalf("原点击应只完成一次首次私聊提示: %+v", got)
			}
			if err := worker.receiveNewSessionMenu(ctx, "second_click", "ou_actor"); err != nil {
				t.Fatal(err)
			}
			waitForScope(t, worker, "chat:oc_private")
			if store.binding("chat:oc_private") != "" || len(requests.snapshot()) != 1 {
				t.Fatal("新一次点击应重置当前会话")
			}
		})
	}
}

func TestNewSessionMenuOnlyResetsClickingPrivateChat(t *testing.T) {
	server, creates, requests := omaTestServer(t, 0)
	store := &fakeRuntimeStore{
		bindings:    map[string]string{"chat:oc_private": "sesn_1", "chat:oc_other": "sesn_other"},
		directChats: map[string]string{"ou_actor": "oc_private"},
	}
	worker, _ := testWorker(t, store, server.URL)
	worker.record.Mode = "pairing"
	store.pairings = []db.ChannelPairingRecord{{Kind: "user", Target: "ou_actor", Status: "rejected"}}
	if err := worker.receiveNewSessionMenu(t.Context(), "event_denied", "ou_actor"); err != nil {
		t.Fatal(err)
	}
	if store.binding("chat:oc_private") != "sesn_1" || len(requests.snapshot()) != 0 {
		t.Fatal("未获授权的菜单点击不能中断或重置会话")
	}
	store.pairings[0].Status = "approved"
	for range 2 {
		if err := worker.receiveNewSessionMenu(t.Context(), "event_allowed", "ou_actor"); err != nil {
			t.Fatal(err)
		}
	}
	waitForScope(t, worker, "chat:oc_private")
	if store.binding("chat:oc_private") != "" || store.binding("chat:oc_other") != "sesn_other" {
		t.Fatal("菜单只能移除点击者的私聊会话绑定")
	}
	if got := requests.snapshot(); len(got) != 1 || !strings.Contains(got[0], "user.interrupt") || creates.Load() != 0 {
		t.Fatalf("菜单应只中断一次，并在收到下一条消息前延迟新建会话: %v %d", got, creates.Load())
	}
}

func TestRestartPreservesPreparedBatchWithoutPlatformSDK(t *testing.T) {
	server, creates, requests := omaTestServer(t, 0)
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, _ := testWorker(t, store, server.URL)
	worker.record.ChannelType = "other"
	worker.adapter = &independentAdapter{online: worker.online.Store}
	var anchor db.ChannelInput
	for _, id := range []string{"a", "b"} {
		msg := &channelMessage{MessageID: id, MessageIDs: []string{id}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: id}
		payload, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		row, _, err := store.ReceiveChannelInput(t.Context(), worker.inputScope(), db.ChannelInput{MessageID: id, ScopeKey: "chat:oc_1", Payload: string(payload)})
		if err != nil {
			t.Fatal(err)
		}
		if _, found, err := store.ClaimChannelInput(t.Context(), worker.inputScope(), row.UUID, "departed"); err != nil || !found {
			t.Fatalf("原实例未认领: %v %v", found, err)
		}
		anchor = row
	}
	msg := &channelMessage{MessageID: "b", MessageIDs: []string{"a", "b"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "甲\n\n乙"}
	payload, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.PrepareChannelInputBatch(t.Context(), worker.inputScope(), "departed", db.ChannelInputBatch{MessageIDs: msg.MessageIDs, ScopeKey: "chat:oc_1", Payload: string(payload)}); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	row := store.inputs[anchor.UUID]
	row.LeaseUntil = time.Now().Add(-time.Second)
	store.inputs[anchor.UUID] = row
	store.mu.Unlock()
	worker.restoreInputs(t.Context())
	waitForScope(t, worker, "chat:oc_1")
	if len(requests.snapshot()) != 1 || creates.Load() != 0 || !strings.Contains(requests.snapshot()[0], `甲\n\n乙`) || !strings.Contains(requests.snapshot()[0], `"channel_message_ids":["a","b"]`) || !strings.Contains(requests.snapshot()[0], `"channel_type":"other"`) {
		t.Fatalf("恢复不能拆散原批次或依赖飞书SDK: %v creates=%d", requests.snapshot(), creates.Load())
	}
}

func TestRejectedIdentityInputDoesNotRecoverAfterEnable(t *testing.T) {
	server, creates, requests := omaTestServer(t, 0)
	store := &fakeRuntimeStore{}
	worker, _ := testWorker(t, store, server.URL)
	worker.supervisor.ingress = holdIngress{}
	if err := worker.receiveChannelMessage(t.Context(), &channelMessage{MessageID: "rejected", ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "停用期间的请求"}); err != nil {
		t.Fatal(err)
	}
	worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
	waitForScope(t, worker, "chat:oc_1")
	store.mu.Lock()
	for _, row := range store.inputs {
		if row.State != "handed_off" {
			t.Errorf("已拒绝消息仍可恢复：%s", row.State)
		}
	}
	store.mu.Unlock()
	worker.supervisor.ingress = nil
	worker.restoreInputs(t.Context())
	worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
	waitForScope(t, worker, "chat:oc_1")
	if creates.Load() != 0 || len(requests.snapshot()) != 0 {
		t.Fatal("重新启用后补跑了已拒绝的消息")
	}
}

func TestFailedSessionCreationCompletesInputAfterNotice(t *testing.T) {
	for _, replyFails := range []bool{false, true} {
		t.Run(map[bool]string{false: "失败提示已送达不再重试", true: "失败提示未送达保留重试"}[replyFails], func(t *testing.T) {
			attempts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts++
				http.Error(w, "boom", http.StatusInternalServerError)
			}))
			defer server.Close()
			store := &fakeRuntimeStore{}
			worker, channel := testWorker(t, store, server.URL)
			if replyFails {
				channel.sendErr = errors.New("飞书暂时不可达")
			}
			if err := worker.receiveChannelMessage(t.Context(), &channelMessage{MessageID: "fail_once", ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "帮我整理"}); err != nil {
				t.Fatal(err)
			}
			worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
			waitForScope(t, worker, "chat:oc_1")
			store.mu.Lock()
			id := store.inputKeys[inputStoreKey(worker.inputScope(), "fail_once")]
			row := store.inputs[id]
			wantState := "handed_off"
			if replyFails {
				wantState = "prepared"
			}
			if row.State != wantState {
				store.mu.Unlock()
				t.Fatalf("失败后输入状态错误: state=%s want=%s", row.State, wantState)
			}
			row.LeaseUntil = time.Now().Add(-time.Second)
			store.inputs[id] = row
			store.mu.Unlock()
			channel.sendErr = nil
			worker.restoreInputs(t.Context())
			worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
			waitForScope(t, worker, "chat:oc_1")
			wantAttempts := 1
			if replyFails {
				wantAttempts = 2
			}
			if attempts != wantAttempts || len(channel.text()) != 1 || !strings.Contains(channel.text()[0], "OMA 会话创建失败") {
				t.Fatalf("失败重试或提示次数不符: attempts=%d want=%d replies=%v", attempts, wantAttempts, channel.text())
			}
		})
	}
}

func TestUnconfirmedSendCompletesInputWithoutAutoResend(t *testing.T) {
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions/sesn_1"):
			_, _ = w.Write([]byte(`{"id":"sesn_1","status":"idle","agent":{"id":"agent_1","version":1},"environment_id":"env_1","metadata":{"source":"feishu","channel_id":"chnl_1","app_id":"app_1","scope_id":"chat:oc_1"}}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/resources"):
			_, _ = w.Write([]byte(`{"data":[]}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = w.Write([]byte(`{"data":[]}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events"):
			posts++
			http.Error(w, "upstream timeout", http.StatusGatewayTimeout)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
	worker, channel := testWorker(t, store, server.URL)
	if err := worker.receiveChannelMessage(t.Context(), &channelMessage{MessageID: "unconfirmed_send", ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "只发一次"}); err != nil {
		t.Fatal(err)
	}
	worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
	waitForScope(t, worker, "chat:oc_1")
	store.mu.Lock()
	id := store.inputKeys[inputStoreKey(worker.inputScope(), "unconfirmed_send")]
	row := store.inputs[id]
	row.LeaseUntil = time.Now().Add(-time.Second)
	store.inputs[id] = row
	store.mu.Unlock()
	worker.restoreInputs(t.Context())
	worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
	waitForScope(t, worker, "chat:oc_1")
	if posts != 1 || len(channel.text()) != 1 || !strings.Contains(channel.text()[0], "不会自动重发") {
		t.Fatalf("提交结果未确认不应自动重发或刷屏: posts=%d replies=%v", posts, channel.text())
	}
}

func TestDeliveryAndCredentialFailuresCompleteInputWithoutSpam(t *testing.T) {
	for _, tc := range []struct {
		name       string
		wantNotice string
		setup      func(*testing.T, *fakeRuntimeStore, *channelWorker) (*channelMessage, db.ChannelInput)
		handler    func(http.ResponseWriter, *http.Request)
		directSend bool
	}{
		{
			name:       "凭据读取失败",
			wantNotice: "无法读取会话凭据，请稍后重试。",
			setup: func(t *testing.T, store *fakeRuntimeStore, worker *channelWorker) (*channelMessage, db.ChannelInput) {
				store.credentialErr = errors.New("凭据已停用")
				msg := &channelMessage{MessageID: "cred_fail", MessageIDs: []string{"cred_fail"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "测试凭据"}
				payload, err := json.Marshal(msg)
				if err != nil {
					t.Fatal(err)
				}
				row, _, err := store.ReceiveChannelInput(t.Context(), worker.inputScope(), db.ChannelInput{MessageID: msg.MessageID, ScopeKey: "chat:oc_1", Payload: string(payload)})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok, err := store.ClaimChannelInput(t.Context(), worker.inputScope(), row.UUID, worker.deliveryOwner); err != nil || !ok {
					t.Fatalf("认领失败: %v %v", ok, err)
				}
				row, err = store.PrepareChannelInputBatch(t.Context(), worker.inputScope(), worker.deliveryOwner, db.ChannelInputBatch{MessageIDs: msg.MessageIDs, ScopeKey: "chat:oc_1", Payload: string(payload)})
				if err != nil {
					t.Fatal(err)
				}
				row, err = store.AdvanceChannelInput(t.Context(), worker.inputScope(), row.UUID, worker.deliveryOwner, db.ChannelInputAdvance{State: "prepared", SessionExternalID: "sesn_1"})
				if err != nil {
					t.Fatal(err)
				}
				msg.Input = &row
				return msg, row
			},
		},
		{
			name:       "事件历史读取失败",
			wantNotice: "读取会话事件失败，本轮尚未提交，请稍后重试。",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions/sesn_1") {
					_, _ = w.Write([]byte(`{"id":"sesn_1","status":"idle","agent":{"id":"agent_1","version":1},"environment_id":"env_1","metadata":{"source":"feishu","channel_id":"chnl_1","app_id":"app_1","scope_id":"chat:oc_1"}}`))
					return
				}
				http.Error(w, "events failed", http.StatusInternalServerError)
			},
		},
		{
			name:       "资源基线读取失败",
			wantNotice: "会话资源读取失败，本轮尚未提交，请稍后重试。",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions/sesn_1"):
					_, _ = w.Write([]byte(`{"id":"sesn_1","status":"idle","agent":{"id":"agent_1","version":1},"environment_id":"env_1","metadata":{"source":"feishu","channel_id":"chnl_1","app_id":"app_1","scope_id":"chat:oc_1"}}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				default:
					http.Error(w, "resources failed", http.StatusInternalServerError)
				}
			},
		},
		{
			name:       "产物基线保存失败",
			wantNotice: "保存文件交付基线失败，本轮尚未提交。",
			setup: func(t *testing.T, store *fakeRuntimeStore, worker *channelWorker) (*channelMessage, db.ChannelInput) {
				worker.supervisor.store = &failingPreparationStore{fakeRuntimeStore: store, failAt: 1}
				return nil, db.ChannelInput{}
			},
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions/sesn_1"):
					_, _ = w.Write([]byte(`{"id":"sesn_1","status":"idle","agent":{"id":"agent_1","version":1},"environment_id":"env_1","metadata":{"source":"feishu","channel_id":"chnl_1","app_id":"app_1","scope_id":"chat:oc_1"}}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/resources"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				default:
					http.NotFound(w, r)
				}
			},
		},
		{
			name:       "附件准备失败",
			wantNotice: "附件准备失败，本轮尚未提交：",
			setup: func(t *testing.T, _ *fakeRuntimeStore, _ *channelWorker) (*channelMessage, db.ChannelInput) {
				return &channelMessage{
					MessageID: "audio_fail",
					ChatID:    "oc_1",
					ChatType:  "p2p",
					UserID:    "actor",
					Resources: []channelAttachment{{Type: "audio", FileKey: "file_audio", FileName: "voice.ogg"}},
				}, db.ChannelInput{}
			},
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sessions/sesn_1"):
					_, _ = w.Write([]byte(`{"id":"sesn_1","status":"idle","agent":{"id":"agent_1","version":1},"environment_id":"env_1","metadata":{"source":"feishu","channel_id":"chnl_1","app_id":"app_1","scope_id":"chat:oc_1"}}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/resources"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				default:
					http.NotFound(w, r)
				}
			},
		},
		{
			name:       "普通消息发送失败",
			wantNotice: "消息发送失败，请稍后重试。",
			directSend: true,
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/events"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/resources"):
					_, _ = w.Write([]byte(`{"data":[]}`))
				default:
					http.Error(w, "send failed", http.StatusInternalServerError)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := tc.handler
			if handler == nil {
				handler = func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) }
			}
			server := httptest.NewServer(http.HandlerFunc(handler))
			defer server.Close()
			store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
			worker, channel := testWorker(t, store, server.URL)
			var msg *channelMessage
			var row db.ChannelInput
			if tc.setup != nil {
				msg, row = tc.setup(t, store, worker)
			}
			switch {
			case tc.directSend:
				payload, err := json.Marshal(&channelMessage{ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "测试发送失败"})
				if err != nil {
					t.Fatal(err)
				}
				r, _, err := store.ReceiveChannelInput(t.Context(), worker.inputScope(), db.ChannelInput{MessageID: "direct_send_fail", ScopeKey: "chat:oc_1", Payload: string(payload)})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok, err := store.ClaimChannelInput(t.Context(), worker.inputScope(), r.UUID, worker.deliveryOwner); err != nil || !ok {
					t.Fatalf("认领失败: %v %v", ok, err)
				}
				r, err = store.PrepareChannelInputBatch(t.Context(), worker.inputScope(), worker.deliveryOwner, db.ChannelInputBatch{MessageIDs: []string{"direct_send_fail"}, ScopeKey: "chat:oc_1", Payload: string(payload)})
				if err != nil {
					t.Fatal(err)
				}
				row = r
				task := worker.startReplyTask(t.Context(), "chat:oc_1", "sesn_1")
				worker.deliver(task, &channelMessage{ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "测试发送失败", Input: &row}, "key")
			case row.UUID != "":
				worker.runScoped(t.Context(), worker.enqueueScope("chat:oc_1"), msg, msg.Content)
			default:
				if msg == nil {
					msg = &channelMessage{MessageID: "msg_" + tc.name, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "测试" + tc.name}
				}
				if err := worker.receiveChannelMessage(t.Context(), msg); err != nil {
					t.Fatal(err)
				}
				worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
				waitForScope(t, worker, "chat:oc_1")
				store.mu.Lock()
				row = store.inputs[store.inputKeys[inputStoreKey(worker.inputScope(), msg.MessageID)]]
				store.mu.Unlock()
			}
			store.mu.Lock()
			saved := store.inputs[row.UUID]
			saved.LeaseUntil = time.Now().Add(-time.Second)
			store.inputs[row.UUID] = saved
			store.mu.Unlock()
			if saved.State != "handed_off" {
				t.Fatalf("失败后未结束输入交接: state=%s replies=%v", saved.State, channel.text())
			}
			worker.restoreInputs(t.Context())
			worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
			waitForScope(t, worker, "chat:oc_1")
			if len(channel.text()) != 1 || !strings.Contains(channel.text()[0], tc.wantNotice) {
				t.Fatalf("失败提示内容或次数不符: got=%v want=%q", channel.text(), tc.wantNotice)
			}
		})
	}
}

type failingBindingStore struct {
	*fakeRuntimeStore
	bindingErr error
}

func (s *failingBindingStore) GetChannelSessionBinding(ctx context.Context, channelID, scopeKey string) (string, error) {
	if s.bindingErr != nil {
		return "", s.bindingErr
	}
	return s.fakeRuntimeStore.GetChannelSessionBinding(ctx, channelID, scopeKey)
}

func TestAcceptedInputFailurePreservesReplyRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeRuntimeStore, *channelWorker) func()
	}{
		{
			name: "凭据读取失败",
			setup: func(store *fakeRuntimeStore, _ *channelWorker) func() {
				store.credentialErr = errors.New("凭据临时读取失败")
				return func() { store.credentialErr = nil }
			},
		},
		{
			name: "绑定读取失败",
			setup: func(store *fakeRuntimeStore, worker *channelWorker) func() {
				failing := &failingBindingStore{fakeRuntimeStore: store, bindingErr: errors.New("绑定临时读取失败")}
				worker.supervisor.store = failing
				return func() { failing.bindingErr = nil }
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _, requests := omaTestServer(t, 0)
			store := &fakeRuntimeStore{bindings: map[string]string{"chat:oc_1": "sesn_1"}}
			worker, channel := testWorker(t, store, server.URL)
			msg := &channelMessage{MessageID: "accepted_reply", MessageIDs: []string{"accepted_reply"}, ChatID: "oc_1", ChatType: "p2p", UserID: "actor", Content: "已经提交的消息"}
			payload, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			row, _, err := store.ReceiveChannelInput(t.Context(), worker.inputScope(), db.ChannelInput{MessageID: msg.MessageID, ScopeKey: "chat:oc_1", Payload: string(payload)})
			if err != nil {
				t.Fatal(err)
			}
			if _, ok, err := store.ClaimChannelInput(t.Context(), worker.inputScope(), row.UUID, worker.deliveryOwner); err != nil || !ok {
				t.Fatalf("认领失败: %v %v", ok, err)
			}
			if _, err := store.PrepareChannelInputBatch(t.Context(), worker.inputScope(), worker.deliveryOwner, db.ChannelInputBatch{MessageIDs: msg.MessageIDs, ScopeKey: "chat:oc_1", Payload: string(payload)}); err != nil {
				t.Fatal(err)
			}
			row, err = store.AdvanceChannelInput(t.Context(), worker.inputScope(), row.UUID, worker.deliveryOwner, db.ChannelInputAdvance{State: "accepted", SessionExternalID: "sesn_1", InputEventID: "evt_user_1"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.PrepareChannelReplyDelivery(t.Context(), worker.deliveryScope(), db.ChannelReplyDelivery{
				ChannelExternalID: worker.record.ExternalID, ChannelType: worker.record.ChannelType, AccountID: worker.record.AppID,
				InputEventID: "evt_user_1", SessionExternalID: "sesn_1", ScopeKey: "chat:oc_1", MessageID: msg.MessageID, ChatID: msg.ChatID, ChatType: msg.ChatType, ActorID: msg.UserID,
			}); err != nil {
				t.Fatal(err)
			}
			recoverFailure := tc.setup(store, worker)
			store.mu.Lock()
			row.LeaseUntil = time.Now().Add(-time.Second)
			store.inputs[row.UUID] = row
			store.mu.Unlock()
			worker.restoreInputs(t.Context())
			worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
			waitForScope(t, worker, "chat:oc_1")
			store.mu.Lock()
			failed := store.inputs[row.UUID]
			store.mu.Unlock()
			if failed.State != "accepted" || len(channel.text()) != 0 || len(requests.snapshot()) != 0 {
				t.Fatalf("临时失败不应结束已接受输入或发送提示: state=%s replies=%v requests=%v", failed.State, channel.text(), requests.snapshot())
			}
			recoverFailure()
			store.mu.Lock()
			row = store.inputs[row.UUID]
			row.LeaseUntil = time.Now().Add(-time.Second)
			store.inputs[row.UUID] = row
			store.mu.Unlock()
			worker.restoreInputs(t.Context())
			worker.adapter.(*feishuChannel).Incoming.FlushAll(t.Context())
			waitForScope(t, worker, "chat:oc_1")
			store.mu.Lock()
			recovered := store.inputs[row.UUID]
			store.mu.Unlock()
			if recovered.State != "handed_off" || len(requests.snapshot()) != 0 {
				t.Fatalf("恢复后应继续交付原回复且不重复提交: state=%s requests=%v", recovered.State, requests.snapshot())
			}
		})
	}
}
