package mistralsync

import (
	"log/slog"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
	"wb2api/internal/upstream/mistral"
)

// HealQuotaRejections scans loaded Mistral records on startup and clears stale
// rejectedReason values previously written on HTTP 402 ("额度耗尽..."), leaving
// true authentication/manual rejections untouched.
func HealQuotaRejections(p *pool.Pool, persist func(*accounts.Record) error, log *slog.Logger, now time.Time) int {
	if p == nil {
		return 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	healed := 0
	for _, acc := range p.All() {
		if acc == nil {
			continue
		}
		rec := acc.Record()
		if rec == nil || !realm.IsMistral(rec.Realm) {
			continue
		}
		updated, ok := mistral.HealQuotaRejection(rec, now)
		if !ok {
			continue
		}
		if persist != nil {
			if err := persist(updated); err != nil {
				if log != nil {
					log.Warn("mistral quota rejection heal persist failed", "account", acc.UID, "err", err)
				}
				continue
			}
		}
		_, _ = p.Update(acc.UID, func(r *accounts.Record) {
			if next, changed := mistral.HealQuotaRejection(r, now); changed && next != nil {
				*r = *next
			}
		})
		healed++
		if log != nil {
			log.Info("healed stale mistral quota rejection", "account", acc.UID)
		}
	}
	return healed
}
