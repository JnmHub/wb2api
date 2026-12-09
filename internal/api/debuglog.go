package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"wb2api/internal/debuglog"
	"wb2api/internal/store/settings"
)

// DebugLogs serves the per-key debug capture ring buffer.
type DebugLogs struct {
	Store    *debuglog.Store
	Settings *settings.Store
}

func (d *DebugLogs) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	entries, total := d.Store.List(debuglog.Query{
		KeyID: q.Get("key_id"),
		Realm: q.Get("realm"),
		Text:  q.Get("q"),
		Limit: limit,
	})
	if entries == nil {
		entries = []debuglog.Summary{}
	}
	debugKeys := []map[string]any{}
	if d.Settings != nil {
		for _, k := range d.Settings.APIKeys(false) {
			if k.Debug {
				debugKeys = append(debugKeys, map[string]any{
					"id":      k.ID,
					"name":    k.Name,
					"realm":   k.Realm,
					"enabled": k.Enabled,
				})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"capture_keywords": keywords(d.Settings),
		"entries":          entries,
		"total":            total,
		"max_entries":      d.Store.Capacity(),
		"debug_keys":       debugKeys,
	})
}

func keywords(st *settings.Store) []string {
	if f := st.DebugFilter(); f != nil {
		return f.Keywords
	}
	return []string{}
}

func (d *DebugLogs) setKeywords(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Keywords *string `json:"keywords"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&input); err != nil || input.Keywords == nil {
		writeErr(w, 400, "缺少关键词文本")
		return
	}
	f, err := debuglog.NewKeywordFilter(*input.Keywords)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	err = d.Settings.Update(func(doc settings.Doc) error {
		if f == nil {
			delete(doc, "debug_capture_keywords")
		} else {
			doc["debug_capture_keywords"] = strings.Join(f.Keywords, "\n")
		}
		return nil
	})
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"capture_keywords": keywords(d.Settings)})
}

func (d *DebugLogs) get(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid debug log id")
		return
	}
	entry, ok := d.Store.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "debug log entry not found")
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (d *DebugLogs) clear(w http.ResponseWriter, r *http.Request) {
	d.Store.Clear()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// Register adds the debug log routes behind panel auth.
func (d *DebugLogs) Register(mux *http.ServeMux, wrap func(http.Handler) http.Handler) {
	if d.Store == nil {
		return
	}
	h := func(f http.HandlerFunc) http.Handler { return wrap(f) }
	mux.Handle("GET /api/v2/debug-logs", h(d.list))
	mux.Handle("GET /api/v2/debug-logs/{id}", h(d.get))
	mux.Handle("DELETE /api/v2/debug-logs", h(d.clear))
	if d.Settings != nil {
		mux.Handle("PUT /api/v2/debug-logs/keywords", h(d.setKeywords))
	}
}
