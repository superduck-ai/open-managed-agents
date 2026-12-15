package feishu

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	v7 "github.com/larksuite/oapi-sdk-go/v3/service/application/v7"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

func TestConfigureNewSessionMenu(t *testing.T) {
	const empty = `{"code":0,"data":{"items":[]}}`
	const existing = `{"code":0,"data":{"items":[{"status":1,"ability":{"bot":{"bot_menu_enable":true,"bot_menu_display_strategy":2,"bot_menus":[{"menu_id":"platform","menu_content_type":1,"default_name":"Friday 平台","redirect_link":{"pc_url":"https://example.com"},"sort":4}]}}}]}}`
	const configured = `{"code":0,"data":{"items":[{"status":1,"ability":{"bot":{"bot_menu_enable":true,"bot_menus":[{"parent_menu_id":"tools","event_key":"chat_new","menu_content_type":2}]}},"event_infos":[{"event_type":"application.bot.menu_v6"}]}]}}`
	for _, tc := range []struct {
		name, versions, failAt string
		options                contracts.MenuSetupOptions
		want                   []string
		wantErr                bool
	}{
		{name: "缺少权限", versions: `{"code":99991672}`, wantErr: true},
		{name: "读取异常", versions: `{"code":0,"data":{}}`, wantErr: true},
		{name: "未确认的空草稿", versions: empty, wantErr: true},
		{name: "审核中", versions: `{"code":0,"data":{"items":[{"status":3,"ability":{"bot":{}}}]}}`, wantErr: true},
		{name: "订阅失败时保留菜单", versions: existing, options: contracts.MenuSetupOptions{CreatedByRegistration: true}, failAt: "config", want: []string{"config"}, wantErr: true},
		{name: "保存菜单失败不发布", versions: empty, options: contracts.MenuSetupOptions{CreatedByRegistration: true}, failAt: "ability", want: []string{"config", "ability"}, wantErr: true},
		{name: "发布失败可核查", versions: empty, options: contracts.MenuSetupOptions{CreatedByRegistration: true}, failAt: "publish", want: []string{"config", "ability", "publish"}, wantErr: true},
		{name: "手动绑定保留链接及展示形式", versions: existing, want: []string{"ability"}},
		{name: "手动绑定全新应用", versions: empty, options: contracts.MenuSetupOptions{EmptyDraft: true}, want: []string{"ability"}},
		{name: "授权新建提交发布", versions: empty, options: contracts.MenuSetupOptions{CreatedByRegistration: true}, want: []string{"config", "ability", "publish"}},
		{name: "已配置的子菜单不重复发布", versions: configured, options: contracts.MenuSetupOptions{CreatedByRegistration: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				api := path.Base(r.URL.Path)
				switch api {
				case "internal":
					_, _ = io.WriteString(w, `{"code":0,"tenant_access_token":"token","expire":7200}`)
					return
				case "app_versions":
					if r.Method != "GET" || r.URL.Query().Get("order") != "0" || r.URL.Query().Get("page_size") != "1" {
						t.Errorf("版本查询不正确：%v", r.URL)
					}
					_, _ = io.WriteString(w, tc.versions)
					return
				}
				writes = append(writes, api)
				body, _ := io.ReadAll(r.Body)
				switch api {
				case "config":
					if r.Method != "PATCH" || !strings.Contains(string(body), menuSubscription) || strings.Contains(string(body), "remove_events") {
						t.Errorf("事件增量更新错误：%s", body)
					}
				case "ability":
					var patch struct {
						Bot struct {
							Menus []struct {
								Name string `json:"default_name"`
								Key  string `json:"event_key"`
								Kind int    `json:"menu_content_type"`
								Sort int    `json:"sort"`
								Link struct {
									PC string `json:"pc_url"`
								} `json:"redirect_link"`
							} `json:"bot_menus"`
							Strategy int `json:"bot_menu_display_strategy"`
						} `json:"bot"`
					}
					if err := json.Unmarshal(body, &patch); err != nil || len(patch.Bot.Menus) == 0 {
						t.Errorf("未写入菜单：%s", body)
						return
					}
					last := patch.Bot.Menus[len(patch.Bot.Menus)-1]
					if last.Name != "新建会话" || last.Key != newSessionEventKey || last.Kind != 2 {
						t.Errorf("新菜单有误：%+v", last)
					}
					if tc.versions == existing && (len(patch.Bot.Menus) != 2 || patch.Bot.Menus[0].Link.PC != "https://example.com" || last.Sort != 5 || patch.Bot.Strategy != 2) {
						t.Errorf("原菜单配置或顺序改变：%s", body)
					}
				case "publish":
					if r.Method != "POST" {
						t.Errorf("发布方法错误：%s", r.Method)
					}
				default:
					t.Errorf("未知调用：%s", r.URL)
				}
				if api == tc.failAt {
					_, _ = io.WriteString(w, `{"code":210017}`)
					return
				}
				_, _ = io.WriteString(w, `{"code":0,"data":{"version_id":"oav_1"}}`)
			}))
			defer server.Close()
			client := lark.NewClient("cli_test", "secret", lark.WithOpenBaseUrl(server.URL))
			notice, err := configureNewSessionMenu(t.Context(), client, "cli_test", tc.options)
			if (err != nil) != tc.wantErr || !slices.Equal(writes, tc.want) {
				t.Fatalf("结果 %q / %v，写请求 %v", notice, err, writes)
			}
		})
	}
}

func TestNewSessionMenuCapacityAndEnablement(t *testing.T) {
	root := &v7.BotMenuNode{MenuContentType: new(3)}
	full := &v7.AppAbilityBot{BotMenuDisplayStrategy: new(1), BotMenus: []*v7.BotMenuNode{root, root, root}}
	if patch, err := newSessionMenuPatch(full); err == nil || patch != nil {
		t.Fatal("一级菜单已满时不应覆盖菜单")
	}
	event := &v7.BotMenuNode{MenuContentType: new(2), EventKey: new("chat_new"), ParentMenuId: new("tools")}
	full.BotMenus = append(full.BotMenus, event)
	patch, err := newSessionMenuPatch(full)
	if err != nil || patch == nil || patch.BotMenuEnable == nil || !*patch.BotMenuEnable || !slices.Equal(patch.BotMenus, full.BotMenus) {
		t.Fatalf("应启用已有的菜单，保留其结构：%v / %v", patch, err)
	}
}
