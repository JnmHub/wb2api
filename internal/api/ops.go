package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"wb2api/internal/activity"
	"wb2api/internal/agents"
	"wb2api/internal/atrest"
	"wb2api/internal/codeartsync"
	"wb2api/internal/gateway/openai"
	"wb2api/internal/jobs"
	"wb2api/internal/mistralsync"
	"wb2api/internal/ops"
	"wb2api/internal/pool"
	"wb2api/internal/quota"
	"wb2api/internal/raccoonsync"
	"wb2api/internal/realm"
	"wb2api/internal/refresh"
	"wb2api/internal/scheduler"
	"wb2api/internal/store/accounts"
	"wb2api/internal/store/settings"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
)

// Prober tests an account with a real request.
type Prober interface {
	Probe(ctx context.Context, acc *pool.Account, model string) openai.ProbeResult
}

// upstreamAction builds the job function of a batch action that talks to the
// vendor.
func resultErr(r ops.Result) error {
	if r.OK {
		return nil
	}
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return errors.New(r.Msg)
}

// upstreamAction builds the job function of a batch action that talks to the
// vendor.
func (a *Accounts) upstreamAction(b batchReq) (jobs.Func, error) {
	if a.Ops == nil {
		return nil, errors.New("account operations are not available")
	}
	model, _ := b.Params["model"].(string)
	return func(ctx context.Context, uid string) error {
		acc := a.Pool.Get(uid)
		if acc == nil {
			return errors.New("account no longer exists")
		}
		if len(b.UIDs) == 1 {
			switch {
			case realm.IsCodeArts(acc.Realm) && (b.Action == "checkin" || b.Action == "refresh_credits"):
				ctx = refresh.WithManualCodeArts(ctx, uid)
			case realm.IsRaccoon(acc.Realm) && (b.Action == "checkin" || b.Action == "refresh_credits" || b.Action == "sync_profile"):
				ctx = refresh.WithManualRaccoon(ctx, uid)
			}
		}
		return a.Gate.Do(ctx, func() error {
			if acc.Realm == realm.MistralVibe && b.Action != "refresh_credits" && b.Action != "test" {
				return errors.New("operation unavailable for Mistral Vibe")
			}
			switch b.Action {
			case "refresh_credits":
				if acc.Realm == realm.MistralVibe {
					var usage map[string]any
					if err := mistralvibe.JSON(ctx, "usage", acc.Record().AccessToken, nil, &usage); err != nil {
						return err
					}
					if msg, _ := usage["error"].(string); msg != "" {
						return errors.New(msg)
					}
					return nil
				}
				if realm.IsGoogleAIPlan(acc.Record().Realm) {
					return errors.New("Google AI Ultra 套餐不提供余额查询接口")
				}
				if realm.IsCustom(acc.Record().Realm) {
					_, err := RefreshCustomAccountBalance(ctx, a.Store, a.Pool, a.Up, a.Persist, acc)
					return err
				}
				if realm.IsMistral(acc.Record().Realm) {
					if a.Mistral == nil {
						return errors.New("mistral channel is not enabled")
					}
					_, err := a.Mistral.Balance(ctx, acc)
					return err
				}
				if realm.IsRaccoon(acc.Record().Realm) {
					if a.Raccoon == nil {
						return errors.New("raccoon channel is not enabled")
					}
					_, err := a.Raccoon.Credits(ctx, acc)
					return err
				}
				if realm.IsCodeArts(acc.Record().Realm) && a.CodeArts != nil {
					_, err := a.CodeArts.Balance(ctx, acc)
					return err
				}
				return resultErr(a.Ops.FetchCredits(ctx, acc))
			case "checkin":
				if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
					return errors.New("当前渠道不支持签到")
				}
				// The three channels have unrelated check-in APIs: Huawei
				// claims credit campaigns, raccoon triggers the desktop grant
				// and verifies the ledger, WorkBuddy claims its own.
				if realm.IsRaccoon(acc.Record().Realm) {
					if a.Raccoon == nil {
						return errors.New("raccoon channel is not enabled")
					}
					result, err := a.Raccoon.Checkin(ctx, acc)
					if err != nil {
						return err
					}
					if !result.Success {
						return errors.New(orDefault(result.Message, "尚未确认小浣熊签到入账"))
					}
					return nil
				}
				if realm.IsCodeArts(acc.Record().Realm) {
					return a.checkinCodeArts(ctx, acc)
				}
				return resultErr(a.Ops.Checkin(ctx, acc, "manual"))
			case "daily_chat":
				if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
					return errors.New("当前渠道不支持每日活跃")
				}
				return resultErr(a.Ops.DailyChat(ctx, acc, "manual"))
			case "daily_chat_web":
				if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
					return errors.New("当前渠道不支持网页活跃")
				}
				return resultErr(a.Ops.DailyChatWeb(ctx, acc))
			case "report_activity":
				if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
					return errors.New("当前渠道不支持活跃上报")
				}
				return resultErr(a.Ops.ReportActivity(ctx, acc, "manual"))
			case "sync_profile":
				if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
					return errors.New("当前渠道不支持同步昵称")
				}
				return resultErr(syncAccountProfile(ctx, acc, a.Ops, a.Raccoon))
			case "test":
				if a.Prober == nil {
					return errors.New("the account test is not available")
				}
				r := a.Prober.Probe(ctx, acc, model)
				if !r.OK {
					return errors.New(r.Error)
				}
			case "discover_models":
				// The service is shared with the background scan, so a manual
				// refresh and a scheduled one never run at the same time. The
				// mistral channel has no console-side catalogue: the key's own
				// GET /v1/models is the authority, and the same pass refreshes
				// the plan/credit figures.
				if _, err := discoverMistralList(ctx, acc, a.Persist, a.Mistral); err != nil {
					return err
				}
				if a.Mistral != nil {
					_, err := a.Mistral.Balance(ctx, acc)
					return err
				}
				return nil
			}
			return nil
		})
	}, nil
}

// discoverMistralModels reads a key's own catalogue (GET /v1/models) and stores
// it on the account, then refreshes the plan/credit figures. A rejected key is
// parked here as well: the panel's only manual "is this key alive" button must
// record the same verdict a live request would.
func discoverMistralModels(ctx context.Context, acc *pool.Account, persist func(*accounts.Record) error) error {
	if acc == nil || !realm.IsMistral(acc.Realm) {
		return errors.New("仅 mistral 渠道支持刷新模型目录")
	}
	client := mistral.New(nil)
	rec := acc.Record()
	models, err := mistral.Discover(ctx, client, rec, func(next *accounts.Record) error {
		if persist == nil {
			return nil
		}
		return persist(next)
	})
	if err != nil {
		if errors.Is(err, mistral.ErrKeyRejected) {
			if persist != nil {
				_ = persist(mistral.WithRejection(rec, "Key 被上游拒绝", time.Now()))
			}
		}
		return err
	}
	if plan, perr := mistral.ProbeBalance(ctx, client, rec); perr == nil && plan != nil && persist != nil {
		_ = persist(mistral.WithMistralFields(rec, func(fields map[string]any) {
			fields["plan"] = plan.Name
			if plan.HasCredit {
				fields["creditUsd"] = plan.CreditUSD
			}
		}))
	}
	if persist == nil {
		return nil
	}
	if healed, ok := mistral.HealQuotaRejection(acc.Record(), time.Now()); ok {
		if err := persist(healed); err != nil {
			return err
		}
	}
	_ = models
	return nil
}

func syncAccountProfile(ctx context.Context, acc *pool.Account, wb *ops.Client, rc *raccoonsync.Service) ops.Result {
	if !realm.IsRaccoon(acc.Realm) {
		return wb.SyncProfile(ctx, acc)
	}
	if rc == nil {
		return ops.Result{Error: "小浣熊渠道未启用"}
	}
	nickname, err := rc.SyncNickname(ctx, acc)
	if err != nil {
		return ops.Result{Error: err.Error()}
	}
	return ops.Result{OK: true, Msg: nickname, Extra: map[string]any{"nickname": nickname}}
}

// Operations serves the single-account actions, login, import / export, the
// activity history and the scheduler.
// Push is the API-key authenticated account push handler, wired from the panel's
// Accounts handler (which owns the settings store).
type Operations struct {
	Ops       *ops.Client
	Pool      *pool.Pool
	Store     *settings.Store
	Up        *upstream.Manager
	Prober    Prober
	Scheduler *scheduler.Scheduler
	Activity  *activity.Log
	Scanner   *quota.Scanner
	AtRest    *atrest.Keyring
	Agents    *agents.Manager
	// Persist stores a changed account record (used by the channel check-in).
	Persist func(*accounts.Record) error
	// CodeArts is the Huawei Cloud channel's operations service (nil = off).
	CodeArts *codeartsync.Service
	// Raccoon is the SenseTime channel's operations service (nil = off).
	Raccoon *raccoonsync.Service
	// Mistral is the mistral.ai channel's operations service (nil = off):
	// per-key catalogue and plan figures, no chore and no refresh grant.
	Mistral *mistralsync.Service
	// CodeArtsLoginBase overrides the snap-access root used by the ticket poll
	// (tests, mock).
	CodeArtsLoginBase string
	// CodeArtsSTSBase overrides the STS root used for the code exchange and the
	// refresh chain (tests, mock).
	CodeArtsSTSBase string
	// GoogleAITokenURL overrides Google's OAuth token endpoint (tests, mock).
	GoogleAITokenURL string

	// Push handles POST /api/v2/accounts/push (nil = disabled).
	Push http.HandlerFunc

	// codeartsLogins holds in-flight CodeArts browser logins.
	codeartsLogins codeartsLogins
	// raccoonLogins holds in-flight raccoon sign-ins (state -> attempt).
	raccoonLogins raccoonLogins
	// googleAILogins holds in-flight Google AI Ultra OAuth sign-ins.
	googleAILogins googleAILogins
}

func (o *Operations) account(w http.ResponseWriter, r *http.Request) *pool.Account {
	acc := o.Pool.Get(r.PathValue("uid"))
	if acc == nil {
		writeErr(w, http.StatusNotFound, "no such account")
	}
	return acc
}

func (o *Operations) action(w http.ResponseWriter, r *http.Request) {
	acc := o.account(w, r)
	if acc == nil {
		return
	}
	var in struct {
		Model string `json:"model"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	timeout := 3 * time.Minute
	if r.PathValue("name") == "daily-chat-web" {
		timeout = 20 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
	defer cancel()
	var res any
	name := r.PathValue("name")
	if acc.Realm == realm.MistralVibe && name != "credits" && name != "test" {
		writeErr(w, http.StatusBadRequest, "operation unavailable for Mistral Vibe")
		return
	}
	if realm.IsRaccoon(acc.Realm) && (name == "checkin" || name == "credits" || name == "sync-profile") {
		ctx = refresh.WithManualRaccoon(ctx, acc.UID)
	}
	if realm.IsCodeArts(acc.Realm) && (name == "checkin" || name == "credits") {
		ctx = refresh.WithManualCodeArts(ctx, acc.UID)
	}
	switch name {
	case "credits":
		if realm.IsCustom(acc.Record().Realm) {
			out := map[string]any{"ok": false, "msg": "", "error": ""}
			bal, err := RefreshCustomAccountBalance(ctx, o.Store, o.Pool, o.Up, o.Persist, acc)
			if err != nil {
				out["error"], out["msg"] = err.Error(), err.Error()
				res = out
				break
			}
			out["ok"] = true
			out["unit"] = "USD"
			out["platform"] = bal.DetectedPlatform
			out["endpoint"] = bal.Endpoint
			out["unlimited"] = bal.Unlimited
			if bal.Unlimited {
				out["msg"] = fmt.Sprintf("无限额度（%s）", bal.DetectedPlatform)
			} else {
				out["remain"] = bal.Remain
				out["total"] = bal.Total
				out["used"] = bal.Used
				if bal.Total > 0 {
					out["msg"] = fmt.Sprintf("剩 $%.2f / $%.2f USD（%s）", bal.Remain, bal.Total, bal.DetectedPlatform)
				} else {
					out["msg"] = fmt.Sprintf("剩 $%.2f USD（%s）", bal.Remain, bal.DetectedPlatform)
				}
			}
			res = out
			break
		}
		// Every channel reports credits through its own endpoint.
		if acc.Realm == realm.MistralVibe {
			var usage map[string]any
			if err := mistralvibe.JSON(ctx, "usage", acc.Record().AccessToken, nil, &usage); err != nil {
				res = map[string]any{"ok": false, "error": err.Error()}
			} else {
				usage["ok"] = usage["error"] == nil
				res = usage
			}
			break
		}
		if realm.IsGoogleAIPlan(acc.Record().Realm) {
			res = map[string]any{"ok": false, "error": "Google AI Ultra 套餐不提供余额查询接口", "msg": "Google AI Ultra 套餐不提供余额查询接口"}
			break
		}
		if realm.IsMistral(acc.Record().Realm) {
			res = o.mistralCredits(ctx, acc)
			break
		}
		if realm.IsRaccoon(acc.Record().Realm) {
			out := map[string]any{"ok": false, "msg": "", "error": ""}
			if o.Raccoon == nil {
				out["error"] = "小浣熊渠道未启用"
				out["msg"] = out["error"]
				res = out
				break
			}
			usage, err := o.Raccoon.Credits(ctx, acc)
			if err != nil {
				out["error"], out["msg"] = err.Error(), err.Error()
				res = out
				break
			}
			out["ok"] = true
			out["remain"] = usage.Available
			out["wallets"] = usage.Wallets
			out["msg"] = fmt.Sprintf("剩 %d 积分", usage.Available)
			res = out
			break
		}
		// The Huawei channel reports credits through its subscription
		// statistics, not through the WorkBuddy billing API.
		if realm.IsCodeArts(acc.Record().Realm) {
			out := map[string]any{"ok": false, "msg": "", "error": ""}
			if o.CodeArts == nil {
				out["error"] = "CodeArts 渠道未启用"
				out["msg"] = out["error"]
				res = out
				break
			}
			b, err := o.CodeArts.Balance(ctx, acc)
			out["remain"], out["total"] = b.Remaining, b.Total
			out["plan"], out["reset"] = b.PlanName, b.ResetDate
			if err != nil {
				out["error"] = err.Error()
				out["msg"] = err.Error()
				res = out
				break
			}
			out["ok"] = true
			switch {
			case b.HasRemaining && b.HasTotal:
				out["msg"] = fmt.Sprintf("剩 %g / %g 积分（%s，%s 重置）", b.Remaining, b.Total, orDefault(b.PlanName, "套餐"), b.ResetDate)
			case b.HasRemaining:
				out["msg"] = fmt.Sprintf("剩 %g 积分", b.Remaining)
			default:
				out["msg"] = "积分信息已刷新，华为未返回可用余额"
			}
			res = out
			break
		}
		res = o.Ops.FetchCredits(ctx, acc)
	case "checkin":
		if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
			res = map[string]any{"ok": false, "error": "当前渠道不支持签到", "msg": "当前渠道不支持签到"}
			break
		}
		// The three channels have unrelated check-in APIs: Huawei claims credit
		// campaigns, raccoon triggers the desktop "home" endpoint and verifies
		// it against the bill ledger, WorkBuddy claims its own.
		if realm.IsRaccoon(acc.Record().Realm) {
			out := map[string]any{"ok": false, "msg": "", "error": ""}
			if o.Raccoon == nil {
				out["error"] = "小浣熊渠道未启用"
				out["msg"] = out["error"]
				res = out
				break
			}
			result, err := o.Raccoon.Checkin(ctx, acc)
			out["ok"] = result.Success && err == nil
			out["msg"] = result.Message
			out["credits"] = result.Credit()
			out["already_completed"] = result.AlreadyCompleted
			if err != nil {
				out["error"] = err.Error()
				if msg, _ := out["msg"].(string); msg == "" {
					out["msg"] = err.Error()
				}
			}
			res = out
			break
		}
		if realm.IsCodeArts(acc.Record().Realm) {
			out := map[string]any{"ok": false, "msg": "", "error": ""}
			if o.CodeArts == nil {
				out["error"] = "CodeArts 渠道未启用"
				out["msg"] = out["error"]
				res = out
				break
			}
			ok, msg, err := o.CodeArts.Checkin(ctx, acc, true)
			out["ok"] = ok && err == nil
			out["msg"] = msg
			if err != nil {
				out["error"] = err.Error()
				if msg == "" {
					out["msg"] = err.Error()
				}
			}
			res = out
			break
		}
		res = o.Ops.Checkin(ctx, acc, "manual")
	case "claim":
		// One-off sign-up grants. Only the raccoon channel has them (WorkBuddy
		// has no claim surface, CodeArts claims during discovery).
		if !realm.IsRaccoon(acc.Record().Realm) {
			writeErr(w, http.StatusNotFound, "unknown action claim")
			return
		}
		out := map[string]any{"ok": false, "msg": "", "error": ""}
		if o.Raccoon == nil {
			out["error"] = "小浣熊渠道未启用"
			out["msg"] = out["error"]
			res = out
			break
		}
		result, err := o.Raccoon.Claim(ctx, acc)
		out["ok"] = err == nil
		out["earned"] = result.Earned
		out["tasks"] = result.Outcomes
		out["msg"] = fmt.Sprintf("领取 %d 积分", result.Earned)
		if len(result.Outcomes) == 0 {
			out["msg"] = "新手任务已全部领取，无需重复请求"
		}
		if err != nil {
			out["error"], out["msg"] = err.Error(), err.Error()
		}
		res = out
	case "daily-chat":
		if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
			res = map[string]any{"ok": false, "error": "当前渠道不支持每日活跃", "msg": "当前渠道不支持每日活跃"}
			break
		}
		res = o.Ops.DailyChat(ctx, acc, "manual")
	case "daily-chat-web":
		if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
			res = map[string]any{"ok": false, "error": "当前渠道不支持网页活跃", "msg": "当前渠道不支持网页活跃"}
			break
		}
		res = o.Ops.DailyChatWeb(ctx, acc)
	case "report-activity":
		if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
			res = map[string]any{"ok": false, "error": "当前渠道不支持活跃上报", "msg": "当前渠道不支持活跃上报"}
			break
		}
		res = o.Ops.ReportActivity(ctx, acc, "manual")
	case "discover-models":
		// The mistral channel's own catalogue, read from the key itself.
		out := map[string]any{"ok": false, "msg": "", "error": ""}
		if !realm.IsMistral(acc.Record().Realm) {
			out["error"] = "仅 mistral 渠道支持刷新模型目录"
			out["msg"] = out["error"]
			res = out
			break
		}
		models, err := discoverMistralList(ctx, acc, o.Persist, o.Mistral)
		if err != nil {
			out["error"], out["msg"] = err.Error(), err.Error()
			res = out
			break
		}
		out["ok"] = true
		out["count"] = len(models)
		out["models"] = models
		out["msg"] = fmt.Sprintf("已同步 %d 个模型", len(models))
		res = out
	case "sync-profile":
		if realm.IsCustom(acc.Record().Realm) || realm.IsGoogleAIPlan(acc.Record().Realm) {
			res = map[string]any{"ok": false, "error": "当前渠道不支持同步昵称", "msg": "当前渠道不支持同步昵称"}
			break
		}
		res = syncAccountProfile(ctx, acc, o.Ops, o.Raccoon)
	case "test":
		if o.Prober == nil {
			writeErr(w, http.StatusNotImplemented, "the account test is not available")
			return
		}
		res = o.Prober.Probe(ctx, acc, in.Model)
	default:
		writeErr(w, http.StatusNotFound, "unknown action "+name)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// mistralModelsRefresh re-reads every mistral key's own catalogue
// (GET /v1/models with that key) so the model page can show the channel without
// the operator opening each account. Shape mirrors the raccoon and CodeArts
// counterparts: one row per account, failures reported per account instead of
// failing the whole call.
func (o *Operations) mistralModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if o.Pool == nil {
		writeErr(w, http.StatusServiceUnavailable, "账号池不可用")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
	defer cancel()
	type row struct {
		UID    string   `json:"uid"`
		OK     bool     `json:"ok"`
		Models []string `json:"models"`
		Error  string   `json:"error,omitempty"`
	}
	rows := make([]row, 0, 8)
	seen := map[string]bool{}
	for _, acc := range o.Pool.All() {
		if acc == nil || !realm.IsMistral(acc.Record().Realm) {
			continue
		}
		// The same key imported twice would only produce duplicate rows.
		if uid := acc.UID; seen[uid] {
			continue
		} else {
			seen[uid] = true
		}
		models, err := discoverMistralList(ctx, acc, o.Persist, o.Mistral)
		out := row{UID: acc.UID, OK: err == nil, Models: models}
		if err != nil {
			out.Error = err.Error()
		}
		rows = append(rows, out)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": rows, "realm": realm.Mistral})
}

// discoverMistralList reads one key's catalogue through the shared service when
// it is wired, and through a one-off client otherwise (tests, single-binary
// setups without the background scan).
func discoverMistralList(ctx context.Context, acc *pool.Account, persist func(*accounts.Record) error, svc *mistralsync.Service) ([]string, error) {
	if svc != nil {
		models, err := svc.Discover(ctx, acc)
		if err != nil {
			return nil, err
		}
		out := make([]string, 0, len(models))
		for _, m := range models {
			out = append(out, m.ID)
		}
		return out, nil
	}
	if err := discoverMistralModels(ctx, acc, persist); err != nil {
		return nil, err
	}
	out := mistral.ModelsDiscovered(acc.Record())
	if len(out) == 0 {
		out = []string{}
	}
	return out, nil
}

// mistralCredits renders the panel's credit row for one mistral key: the plan,
// the official credit figure when the deployment reports one, and the local
// estimate either way (the only exact budget signal an API key gets is a 402).
func (o *Operations) mistralCredits(ctx context.Context, acc *pool.Account) map[string]any {
	out := map[string]any{"ok": false, "msg": "", "error": ""}
	var plan *mistral.Plan
	if o.Mistral != nil {
		p, err := o.Mistral.Balance(ctx, acc)
		plan = p
		if err != nil {
			out["error"] = err.Error()
		}
	} else {
		var cli *mistral.Client
		if o.Up != nil {
			cli = mistral.New(o.Up.LeaseHTTPClient(acc.UID, acc.Proxy()))
		}
		if p, err := mistral.ProbeBalance(ctx, cli, acc.Record()); err == nil {
			plan = p
		} else {
			out["error"] = err.Error()
		}
	}
	// Re-read after Balance updated the live pool record with official figures.
	rec := acc.Record()
	scope := pool.ScopeLabel(mistral.ScopeOfRecord(rec))
	face := mistral.FaceUSDOf(rec)
	spent := mistral.ReadUsage(rec).SpentUSD
	left := face - spent
	if left < 0 {
		left = 0
	}
	out["scope"] = scope
	out["face_usd"] = face
	out["used_usd"] = spent
	out["remain_usd"] = left
	out["ok"] = out["error"] == ""
	if plan != nil {
		out["plan"] = plan.Name
		out["payg_enabled"] = plan.PaygEnabled
		if plan.HasCredit {
			out["credit_usd"] = plan.CreditUSD
		}
		// The official split, echoed so the operator sees both allowances after
		// one refresh: a single "balance" line cannot show that the Vibe side is
		// still full while the Studio side is spent (or the reverse).
		if plan.Budget != nil {
			if plan.Budget.Vibe != nil {
				out["vibe_official"] = map[string]any{
					"initial_budget": plan.Budget.Vibe.InitialBudget,
					"used_usd":       plan.Budget.Vibe.UsedUSD, "remaining_usd": plan.Budget.Vibe.RemainingUSD,
					"usage_percentage": plan.Budget.Vibe.UsagePercentage,
				}
			}
			if plan.Budget.API != nil {
				out["api_official"] = map[string]any{
					"initial_budget": plan.Budget.API.InitialBudget,
					"used_usd":       plan.Budget.API.UsedUSD, "remaining_usd": plan.Budget.API.RemainingUSD,
					"usage_percentage": plan.Budget.API.UsagePercentage,
				}
			}
			out["vibe_billable"] = true
			out["billing_route"] = "metadata"
		}
	}
	if msg, _ := out["error"].(string); msg != "" {
		out["msg"] = fmt.Sprintf("%s；本地估算剩 $%.2f / $%.2f", msg, left, face)
		return out
	}
	if plan != nil && plan.Budget != nil {
		extra := ""
		if plan.Name != "" {
			extra = " · " + plan.Name
		}
		if plan.PaygEnabled {
			extra += " · PAYG"
		}
		out["msg"] = fmt.Sprintf("%s：官方实时余额 $%.2f / $%.2f（已用 $%.2f%s）", scope, left, face, spent, extra)
	} else if plan != nil && plan.HasCredit {
		out["msg"] = fmt.Sprintf("%s：官方余额 $%.2f，本地估算剩 $%.2f / $%.2f", scope, plan.CreditUSD, left, face)
	} else {
		out["msg"] = fmt.Sprintf("%s：本地估算剩 $%.2f / $%.2f（上游不返回余额）", scope, left, face)
	}
	return out
}

func (o *Operations) loginStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Realm     string `json:"realm"`
		Platform  string `json:"platform"`
		ProxySlot string `json:"proxy_slot"`
	}
	if !decode(w, r, &in) {
		return
	}
	if realm.IsGoogleAIPlan(in.Realm) {
		res, err := o.startGoogleAILogin(r, in.ProxySlot)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if realm.IsCodeArts(in.Realm) {
		res, err := o.startCodeArtsLogin(r)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	res, err := o.Ops.LoginStart(r.Context(), in.Realm, in.Platform)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (o *Operations) loginPoll(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if _, ok := o.googleAILogins.get(state); ok {
		writeJSON(w, http.StatusOK, o.pollGoogleAILogin(state))
		return
	}
	if _, ok := o.codeartsLogins.get(state); ok {
		writeJSON(w, http.StatusOK, o.pollCodeArtsLogin(context.WithoutCancel(r.Context()), state))
		return
	}
	writeJSON(w, http.StatusOK, o.Ops.LoginPoll(r.Context(), state))
}

func (o *Operations) loginCancel(w http.ResponseWriter, r *http.Request) {
	var in struct{ State string }
	if !decode(w, r, &in) {
		return
	}
	if _, ok := o.googleAILogins.get(in.State); ok {
		o.googleAILogins.drop(in.State)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if _, ok := o.codeartsLogins.get(in.State); ok {
		o.codeartsLogins.drop(in.State)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": o.Ops.CancelLogin(in.State)})
}

// import accepts the document either as a JSON string (pasted text) or inline.
func (o *Operations) importAccounts(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Document  any    `json:"document"`
		Realm     string `json:"realm"`
		Overwrite bool   `json:"overwrite"`
		DryRun    bool   `json:"dry_run"`
	}
	if !decodeN(w, r, &in, 32<<20) {
		return
	}
	var raw []byte
	switch d := in.Document.(type) {
	case string:
		raw = []byte(d)
	case nil:
		writeErr(w, http.StatusBadRequest, "document is required")
		return
	default:
		b, _ := jsonMarshal(d)
		raw = b
	}
	in.Realm = strings.ToLower(strings.TrimSpace(in.Realm))
	if in.Realm != "" && !realm.Valid(in.Realm) {
		writeErr(w, http.StatusBadRequest, "realm must be a valid built-in or custom channel")
		return
	}
	rows, err := ops.ParseDocumentWithRealm(raw, in.Realm)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(rows) > 5000 {
		writeErr(w, http.StatusBadRequest, "at most 5000 accounts per import")
		return
	}
	rep := o.Ops.Import(rows, in.Realm, in.Overwrite, in.DryRun)
	writeJSON(w, http.StatusOK, map[string]any{"count": len(rows), "dry_run": in.DryRun, "result": rep})
}

func (o *Operations) exportAccounts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var uids []string
	if u := q.Get("uids"); u != "" {
		uids = strings.Split(u, ",")
	}
	doc, err := o.Ops.Export(q.Get("realm"), uids, q.Get("secrets") != "0")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	b, _ := jsonIndent(doc)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="workbuddy-accounts.json"`)
	_, _ = w.Write(b)
}

func (o *Operations) activityList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	f := activity.Filter{Range: q.Get("range"), UID: q.Get("uid"), Task: q.Get("task"), Result: q.Get("result"), Limit: limit}
	switch f.Result {
	case "", "ok", "failed", codeartsync.DailyClaimed, codeartsync.DailyAlready,
		codeartsync.DailyUnavailable, codeartsync.DailyWaiting, codeartsync.DailyPending,
		codeartsync.DailyNeedsLogin, codeartsync.DailyExhausted:
	default:
		writeErr(w, http.StatusBadRequest, "unknown activity result")
		return
	}
	writeJSON(w, http.StatusOK, o.Activity.Query(f))
}

func (o *Operations) schedulerGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, o.Scheduler.Status())
}

func (o *Operations) schedulerPatch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled  *bool                        `json:"enabled"`
		Schedule map[string]any               `json:"schedule"`
		CodeArts *settings.CodeArtsDailyPatch `json:"codearts_daily"`
		Raccoon  *settings.RaccoonDailyPatch  `json:"raccoon_daily"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Raccoon != nil {
		if err := in.Raccoon.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := o.Scheduler.Settings.SetRaccoonDaily(*in.Raccoon); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if in.CodeArts != nil {
		if err := in.CodeArts.Validate(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := o.Scheduler.Settings.SetCodeArtsDaily(*in.CodeArts); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if in.Schedule != nil {
		if _, err := o.Scheduler.Settings.SetScheduleHours(in.Schedule); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if in.Enabled != nil {
		if err := o.Scheduler.Settings.SetSchedulerEnabled(*in.Enabled); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, o.Scheduler.Status())
}

func (o *Operations) schedulerTrigger(w http.ResponseWriter, r *http.Request) {
	if !o.Scheduler.Trigger() {
		writeErr(w, http.StatusConflict, "已有巡检正在执行，请稍候再试")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "msg": "已触发后台调度执行"})
}

func (o *Operations) schedulerTriggerCodeArts(w http.ResponseWriter, r *http.Request) {
	if o.Scheduler.Channel == nil {
		writeErr(w, http.StatusServiceUnavailable, "CodeArts 签到未启用")
		return
	}
	if !o.Scheduler.TriggerCodeArts() {
		writeErr(w, http.StatusConflict, "已有 CodeArts 签到任务正在执行")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "msg": "已触发 CodeArts 签到"})
}

// schedulerTriggerRaccoon runs the raccoon daily task now.
func (o *Operations) schedulerTriggerRaccoon(w http.ResponseWriter, r *http.Request) {
	if o.Scheduler == nil || o.Scheduler.Raccoon == nil {
		writeErr(w, http.StatusServiceUnavailable, "小浣熊签到未启用")
		return
	}
	if !o.Scheduler.TriggerRaccoon() {
		writeErr(w, http.StatusConflict, "已有小浣熊签到任务正在执行，或没有可签到的账号")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "msg": "已触发小浣熊签到"})
}

// Register mounts the endpoints; wrap is the panel authentication.
func (o *Operations) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	h := func(f http.HandlerFunc) http.Handler { return wrap(f) }
	mux.Handle("POST /api/v2/accounts/{uid}/actions/{name}", h(o.action))
	mux.Handle("POST /api/v2/accounts/login/start", h(o.loginStart))
	mux.Handle("GET /api/v2/accounts/login/poll", h(o.loginPoll))
	mux.Handle("POST /api/v2/accounts/login/cancel", h(o.loginCancel))
	mux.Handle("POST /api/v2/codearts/models/refresh", h(o.codeartsModelsRefresh))
	// Raccoon (小浣熊): sign-in, callback landing and catalogue refresh.
	mux.Handle("POST /api/v2/raccoon/login/start", h(o.raccoonLoginStart))
	mux.Handle("GET /api/v2/raccoon/login/poll", h(o.raccoonLoginPoll))
	mux.Handle("POST /api/v2/raccoon/login/complete", h(o.raccoonLoginComplete))
	mux.Handle("POST /api/v2/raccoon/login/cancel", h(o.raccoonLoginCancel))
	// The authorize page navigates the browser here; no panel session is
	// available on that request, so the state parameter is the only credential.
	mux.HandleFunc("GET /api/v2/raccoon/login/callback", o.raccoonLoginCallback)
	mux.Handle("POST /api/v2/raccoon/models/refresh", h(o.raccoonModelsRefresh))
	// Pasting the official client's auth.json (or a bare token) is the fallback
	// that works from any deployment.
	mux.Handle("POST /api/v2/raccoon/accounts/import", h(o.raccoonImportAccount))
	// The mistral channel is one API key per account: no login, no callback,
	// just a paste-a-key form that also records which budget it spends.
	mux.Handle("POST /api/v2/mistral/accounts/import", h(o.mistralImportAccount))
	for _, route := range []string{"POST /api/v2/mistral-vibe/accounts/import", "POST /api/v2/mistral-vibe/login/start", "GET /api/v2/mistral-vibe/login/poll", "POST /api/v2/mistral-vibe/login/cancel"} {
		mux.Handle(route, h(o.vibeLogin))
	}
	mux.Handle("POST /api/v2/mistral/models/refresh", h(o.mistralModelsRefresh))
	// Remote deployments cannot reach the loopback callback; the operator pastes
	// the address bar back into the panel instead.
	mux.Handle("POST /api/v2/codearts/login/complete", h(o.codeartsLoginComplete))
	// Google AI Ultra plan OAuth (PKCE + DPoP).
	mux.Handle("POST /api/v2/google-ai-plan/login/start", h(o.googleAILoginStart))
	mux.Handle("GET /api/v2/google-ai-plan/login/poll", h(o.googleAILoginPoll))
	mux.Handle("POST /api/v2/google-ai-plan/login/complete", h(o.googleAILoginComplete))
	mux.Handle("POST /api/v2/google-ai-plan/login/cancel", h(o.googleAILoginCancel))
	// The portal calls this back from the browser, without the panel session:
	// it must stay unauthenticated.
	mux.HandleFunc("/oauth/callback", o.codeartsCallback)
	mux.Handle("POST /api/v2/accounts/import", h(o.importAccounts))
	// Automation pushes accounts with an API key: no panel session, no CSRF.
	if o.Push != nil {
		mux.HandleFunc("POST /api/v2/accounts/push", o.Push)
	}
	mux.Handle("GET /api/v2/accounts/export", h(o.exportAccounts))
	mux.Handle("GET /api/v2/activity", h(o.activityList))
	mux.Handle("GET /api/v2/scheduler", h(o.schedulerGet))
	mux.Handle("PATCH /api/v2/scheduler", h(o.schedulerPatch))
	mux.Handle("POST /api/v2/scheduler/trigger", h(o.schedulerTrigger))
	mux.Handle("POST /api/v2/scheduler/trigger-codearts", h(o.schedulerTriggerCodeArts))
	mux.Handle("POST /api/v2/scheduler/trigger-raccoon", h(o.schedulerTriggerRaccoon))
	mux.Handle("GET /api/v2/tasks", h(o.tasksGet))
	mux.Handle("POST /api/v2/tasks/run", h(o.tasksRun))
	mux.Handle("POST /api/v2/tasks/travel", h(o.tasksTravel))
	mux.Handle("POST /api/v2/tasks/streak-bonus", h(o.tasksStreak))
	mux.Handle("GET /api/v2/quota-scan", h(o.quotaScanGet))
	mux.Handle("POST /api/v2/quota-scan/run", h(o.quotaScanRun))
	mux.Handle("GET /api/v2/accounts/desktop", h(o.desktopGet))
	mux.Handle("POST /api/v2/accounts/desktop", h(o.desktopPost))
	mux.Handle("GET /api/v2/agents", h(o.agentsGet))
	mux.Handle("POST /api/v2/agents/apply", h(o.agentsApply))
	mux.Handle("POST /api/v2/agents/restore", h(o.agentsRestore))
}
