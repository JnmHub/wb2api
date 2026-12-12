package api

import (
	"net/http"
	"strings"
	"time"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
	"wb2api/internal/upstream/mistralvibe"
)

func (o *Operations) vibeLogin(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	in := struct {
		State string `json:"state"`
		Key   string `json:"key"`
		Name  string `json:"name"`
	}{State: r.URL.Query().Get("state")}
	if r.Method == http.MethodPost && r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	ctx := r.Context()
	switch path {
	case "start", "cancel":
		var out map[string]any
		if err := mistralvibe.JSON(ctx, path, "", in, &out); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		writeJSON(w, 200, out)
		return
	case "poll":
		var poll struct{ Status, Key, Message string }
		if err := mistralvibe.JSON(ctx, "poll", "", in, &poll); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
		if poll.Status != "ok" {
			writeJSON(w, 200, map[string]string{"status": poll.Status, "message": poll.Message})
			return
		}
		in.Key = poll.Key
	case "import":
		if !mistral.LooksLikeKey(in.Key) {
			writeErr(w, 400, "invalid Vibe key")
			return
		}
		var installed any
		if err := mistralvibe.JSON(ctx, "install", "", nil, &installed); err != nil {
			writeErr(w, 502, err.Error())
			return
		}
	default:
		writeErr(w, 404, "unknown Vibe operation")
		return
	}
	key := mistral.StripBearer(in.Key)
	if !mistral.LooksLikeKey(key) {
		writeErr(w, 400, "invalid Vibe key")
		return
	}
	uid := "vibe-" + mistral.Fingerprint(key)
	if o.Pool.Get(uid) == nil {
		rec := &accounts.Record{UID: uid, Realm: realm.MistralVibe, Platform: "ACP", Source: "mistral-vibe", AccessToken: key, Enabled: true, Weight: 1, Nickname: firstNonEmpty(strings.TrimSpace(in.Name), "Mistral Vibe "+uid[5:11]), AddedAt: float64(time.Now().Unix())}
		if o.Persist != nil {
			if err := o.Persist(rec); err != nil {
				writeErr(w, 500, "could not save Vibe account")
				return
			}
		}
		o.Pool.Add(rec)
	}
	if path == "poll" {
		// Consume the temporary credential only after the durable write succeeds.
		var discarded any
		_ = mistralvibe.JSON(ctx, "cancel", "", map[string]string{"state": in.State}, &discarded)
	}
	writeJSON(w, 200, map[string]any{"status": "ok", "ok": true, "uid": uid})
}
