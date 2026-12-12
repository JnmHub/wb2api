package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"wb2api/internal/catalog"
	"wb2api/internal/jsonx"
	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream"
	"wb2api/internal/upstream/googleai"
	"wb2api/internal/upstream/identity"
)

func continueGoogleAIStream(ctx context.Context, wire *upstream.Wire, target string, headers identity.Headers, body []byte, initial io.ReadCloser) io.ReadCloser {
	return googleai.ContinueStream(initial, func(token string) (io.ReadCloser, error) {
		var requestBody map[string]json.RawMessage
		if err := json.Unmarshal(body, &requestBody); err != nil {
			return nil, fmt.Errorf("couldn't prepare Google Interactions continuation: %w", err)
		}
		continuation, err := json.Marshal(token)
		if err != nil {
			return nil, err
		}
		requestBody["continuation_token"] = continuation
		encoded, err := json.Marshal(requestBody)
		if err != nil {
			return nil, err
		}
		resp, err := wire.Do(ctx, upstream.Request{
			Method: http.MethodPost, URL: target, Headers: headers, Body: encoded,
			HeaderTimeout: googleai.StreamTimeout, StandardHTTP: true,
		})
		if err != nil {
			return nil, fmt.Errorf("Google Interactions continuation request failed: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			defer resp.Body.Close()
			detail, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
			return nil, fmt.Errorf("Google Interactions continuation failed (HTTP %d): %s", resp.StatusCode, bytes.TrimSpace(detail))
		}
		return googleai.DecodeBody(resp.Body, resp.Header.Get("Content-Encoding"))
	})
}

func (h *Handler) googleAIRejectsModel(q *request) bool {
	if q == nil || !realm.IsGoogleAIPlan(q.realm) {
		return false
	}
	return q.model == "" || !googleai.AllowsModel(q.model)
}

func (h *Handler) classifyGoogleAI(q *request, acc *pool.Account, status int, retryAfterHdr string, body []byte,
	observed *accounts.Record, now time.Time) (result, bool) {
	if acc == nil || !realm.IsGoogleAIPlan(acc.Realm) {
		return result{}, false
	}
	redacted := redactBody(body, observed)
	verdict := googleai.Classify(status, retryAfterHdr, redacted, now)
	switch verdict.Class {
	case googleai.ClassAuth:
		q.demote(h, acc)
		// Google's guidance (mirrored from OpenCode): on 401 refresh access token
		// and replay once before rotating to another account.
		if h.Refresher != nil && !q.refreshed[acc.UID] {
			q.refreshed[acc.UID] = true
			rctx, cancel := context.WithTimeout(q.r.Context(), 35*time.Second)
			err := h.Refresher.Refresh(rctx, acc)
			cancel()
			if err == nil {
				h.logger().Info("Google AI Ultra HTTP 401; token refreshed, retrying same account", "account", short(acc.UID))
				return result{kind: retrySame, status: status, body: body}, true
			}
			h.logger().Warn("Google AI Ultra token refresh after 401 failed", "account", short(acc.UID), "err", err)
		}
		acc.NoteError("Google OAuth 凭据失效 (HTTP 401)", truncate(string(redacted), 200))
		acc.MarkTokenBad(true)
		return result{kind: retry, status: status, body: body}, true

	case googleai.ClassIneligible:
		acc.MarkTokenBad(true)
		acc.NoteError("账号无可用的 Google AI Ultra 订阅 (HTTP 403)", truncate(string(redacted), 200))
		q.demote(h, acc)
		h.logger().Warn("Google AI Ultra account ineligible; parked", "account", short(acc.UID))
		return result{kind: retry, status: status, body: body}, true

	case googleai.ClassBurst:
		q.at.last429, q.at.last429Detail = true, truncate(string(redacted), 600)
		wait := verdict.Wait
		if wait < time.Second {
			wait = 15 * time.Second
		}
		if rec, isNew := acc.NoteModelError(q.model, verdict.ResetAt, wait, "Google AI Ultra 突发限流 (429)",
			truncate(string(redacted), 200), now); isNew && rec != nil {
			h.persistRecord(rec)
		}
		q.demote(h, acc)
		h.logger().Warn("Google AI Ultra model burst limited", "account", short(acc.UID),
			"model", q.model, "retry_in", wait.Round(time.Second))
		return result{kind: retry, status: status, body: body}, true

	case googleai.ClassAllowance:
		q.at.last429, q.at.last429Detail = true, truncate(string(redacted), 600)
		var until time.Time
		if !verdict.ResetAt.IsZero() {
			until = acc.NoteBalanceCooledUntil("Google AI Ultra 套餐配额已用尽: "+truncate(verdict.Message, 140), verdict.ResetAt, now)
		} else {
			until = acc.NoteBalanceCooled("Google AI Ultra 套餐配额已用尽: "+truncate(verdict.Message, 140), now)
		}
		q.demote(h, acc)
		h.logger().Warn("Google AI Ultra allowance reached; account cooled",
			"account", short(acc.UID), "until", until.Format(time.RFC3339))
		return result{kind: retry, status: status, body: body}, true

	case googleai.ClassRegion:
		acc.CoolDown(now.Add(60 * time.Second))
		acc.NoteError("出口地区不支持 Gemini API (HTTP 400)", truncate(string(redacted), 200))
		q.demote(h, acc)
		h.logger().Warn("Google AI Ultra region not supported; rotating", "account", short(acc.UID))
		return result{kind: retry, status: status, body: body}, true

	case googleai.ClassUnavailable, googleai.ClassRejected:
		return result{kind: stop, status: status, body: body}, true

	case googleai.ClassTransient:
		q.charge(acc, "Google HTTP "+itoa(status), true)
		q.demote(h, acc)
		return result{kind: retry, status: status, body: body}, true
	}
	return result{}, false
}

func (i *Info) googleAIModels() ([]*jsonx.Obj, catalog.Meta) {
	out := make([]*jsonx.Obj, 0, len(googleai.ReleaseModels))
	for _, m := range googleai.ReleaseModels {
		e := jsonx.NewObj()
		e.Set("id", m.ID)
		e.Set("object", "model")
		e.Set("created", 0)
		e.Set("owned_by", realm.GoogleAIPlan)
		e.Set("name", m.DisplayName)
		out = append(out, e)
	}
	return out, catalog.Meta{Source: realm.GoogleAIPlan}
}
