package feishu

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	core "github.com/larksuite/oapi-sdk-go/v3/core"
	v6 "github.com/larksuite/oapi-sdk-go/v3/service/application/v6"
	v7 "github.com/larksuite/oapi-sdk-go/v3/service/application/v7"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
)

const (
	newSessionEventKey = "chat_new"
	menuSubscription   = "application.bot.menu_v6"
)

type menuVersion struct {
	Status  int `json:"status"`
	Ability struct {
		Bot *v7.AppAbilityBot `json:"bot"`
	} `json:"ability"`
	EventInfos []v6.Event `json:"event_infos"`
}

func EnsureNewSessionMenu(ctx context.Context, appID, secret string, options contracts.MenuSetupOptions) (string, error) {
	client := lark.NewClient(appID, secret, lark.WithLogLevel(core.LogLevelError), lark.WithReqTimeout(8*time.Second))
	notice, err := configureNewSessionMenu(ctx, client, appID, options)
	if issue, ok := errors.AsType[menuSetupIssue](err); ok {
		return string(issue), err
	}
	return notice, err
}

func configureNewSessionMenu(ctx context.Context, client *lark.Client, appID string, options contracts.MenuSetupOptions) (string, error) {
	version, err := latestMenuVersion(ctx, client, appID)
	if err != nil {
		return "", err
	}
	if version == nil {
		if !options.CreatedByRegistration && !options.EmptyDraft {
			return "", menuSetupIssue("应用还没有版本。请在飞书创建首个版本后重新保存凭据；若尚无自定义菜单，也可在接入时确认草稿菜单为空")
		}
		version = &menuVersion{}
	} else if version.Status == 3 {
		return "", menuSetupIssue("飞书应用正在审核中，请在审核结束后重新保存凭据")
	}
	bot, err := newSessionMenuPatch(version.Ability.Bot)
	if err != nil {
		return "", err
	}
	subscribed := slices.ContainsFunc(version.EventInfos, func(event v6.Event) bool { return core.StringValue(event.EventType) == menuSubscription })
	if bot == nil && subscribed {
		return "", nil
	}
	if !subscribed && options.CreatedByRegistration {
		config := &v7.PatchApplicationConfigReqBody{Event: &v7.AppConfigEvent{SubscriptionType: new("websocket"), AddEvents: []string{menuSubscription}}}
		response, err := client.Application.V7.ApplicationConfig.Patch(ctx, v7.NewPatchApplicationConfigReqBuilder().AppId(appID).Body(config).Build())
		if err != nil {
			return "", err
		}
		if !response.Success() {
			return "", menuAPIError("订阅菜单事件", response.Code)
		}
	}
	if bot != nil {
		req := v7.NewPatchApplicationAbilityReqBuilder().AppId(appID).Body(&v7.PatchApplicationAbilityReqBody{Bot: bot}).Build()
		response, err := client.Application.V7.ApplicationAbility.Patch(ctx, req)
		if err != nil {
			return "", err
		}
		if !response.Success() {
			return "", menuAPIError("保存机器人菜单", response.Code)
		}
	}
	if !options.CreatedByRegistration {
		if !subscribed {
			return "「新建会话」菜单已配置。请在飞书后台通过长连接订阅机器人自定义菜单事件（application.bot.menu_v6），然后发布应用版本。", nil
		}
		return "「新建会话」菜单已配置，请在飞书开发者后台发布应用版本。", nil
	}
	body := &v7.CreateApplicationPublishReqBody{MobileDefaultAbility: new("bot"), PcDefaultAbility: new("bot"), Remark: new("配置渠道会话菜单"), Changelog: new("在机器人私聊中添加新建会话菜单")}
	response, err := client.Application.V7.ApplicationPublish.Create(ctx, v7.NewCreateApplicationPublishReqBuilder().AppId(appID).Body(body).Build())
	if err != nil {
		return "菜单已配置，请在飞书后台核对发布状态。", err
	}
	if !response.Success() {
		return "", menuAPIError("提交发布，请在飞书后台检查已配置的菜单并发布", response.Code)
	}
	if response.Data == nil || core.StringValue(response.Data.VersionId) == "" {
		return "", menuSetupIssue("菜单已配置，未收到版本 ID，请在飞书后台核对发布状态")
	}
	return "「新建会话」菜单已提交发布，版本生效后即可使用。", nil
}

func latestMenuVersion(ctx context.Context, client *lark.Client, appID string) (*menuVersion, error) {
	response, err := client.Do(ctx, &core.ApiReq{
		HttpMethod:                http.MethodGet,
		ApiPath:                   "/open-apis/application/v6/applications/:app_id/app_versions",
		PathParams:                core.PathParams{"app_id": appID},
		QueryParams:               core.QueryParams{"lang": {"zh_cn"}, "page_size": {"1"}, "order": {"0"}},
		SupportedAccessTokenTypes: []core.AccessTokenType{core.AccessTokenTypeTenant},
	})
	if err != nil {
		return nil, err
	}
	var result struct {
		Code *int `json:"code"`
		Data *struct {
			Items   []menuVersion `json:"items"`
			HasMore *bool         `json:"has_more"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.RawBody, &result); err != nil {
		return nil, err
	}
	if result.Code == nil {
		return nil, menuSetupIssue("飞书未返回版本查询状态")
	}
	if *result.Code != 0 || response.StatusCode != http.StatusOK {
		return nil, menuAPIError("读取应用版本", *result.Code)
	}
	if result.Data == nil || result.Data.Items == nil && (result.Data.HasMore == nil || *result.Data.HasMore) {
		return nil, menuSetupIssue("飞书未返回版本列表")
	}
	if len(result.Data.Items) == 0 {
		return nil, nil
	}
	version := &result.Data.Items[0]
	if version.Ability.Bot == nil {
		return nil, menuSetupIssue("飞书应用版本未返回机器人能力，请启用机器人后重新保存凭据")
	}
	return version, nil
}

type menuSetupIssue string

func (issue menuSetupIssue) Error() string { return string(issue) }

func menuAPIError(action string, code int) error {
	return menuSetupIssue(fmt.Sprintf("飞书%s失败（%d），请检查应用管理权限和版本状态", action, code))
}

func newSessionMenuPatch(existing *v7.AppAbilityBot) (*v7.AppAbilityBot, error) {
	if existing == nil {
		existing = &v7.AppAbilityBot{}
	}
	menus := slices.Clone(existing.BotMenus)
	strategy := existing.BotMenuDisplayStrategy
	if strategy == nil || *strategy == 0 {
		strategy = new(3)
	}
	patch := &v7.AppAbilityBot{Enable: new(true), BotMenuEnable: new(true), BotMenuDisplayStrategy: strategy, BotMenus: menus}
	roots, nextSort := 0, 0
	for _, menu := range menus {
		if menu == nil {
			return nil, menuSetupIssue("飞书返回了空菜单节点")
		}
		if core.StringValue(menu.EventKey) == newSessionEventKey && core.IntValue(menu.MenuContentType) == 2 {
			if existing.BotMenuEnable != nil && *existing.BotMenuEnable {
				return nil, nil
			}
			return patch, nil
		}
		if core.StringValue(menu.ParentMenuId) == "" {
			roots++
			nextSort = max(nextSort, core.IntValue(menu.Sort)+1)
		}
	}
	if len(menus) >= 10 || roots >= 5 || *strategy != 3 && roots >= 3 {
		return nil, menuSetupIssue("飞书一级菜单或菜单总数已满，请先腾出一个位置")
	}
	patch.BotMenus = append(menus, &v7.BotMenuNode{
		Sort: new(min(nextSort, 999999)), DefaultName: new("新建会话"),
		I18nName:        map[string]string{"zh_cn": "新建会话"},
		MenuContentType: new(2), EventKey: new(newSessionEventKey),
	})
	return patch, nil
}
