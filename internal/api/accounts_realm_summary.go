package api

import (
	"sort"
	"time"

	"wb2api/internal/pool"
	"wb2api/internal/realm"
	"wb2api/internal/upstream/mistral"
)

// The accounts page used to draw one "remaining credits" card per WorkBuddy
// exit and nothing else, because only those two channels report a credit
// balance. The other three channels are equally real and each one reports a
// different unit:
//
//	intl / cn      credits ("积分"), with expiry packages
//	codearts       points earned by the daily check-in, no balance endpoint
//	raccoon        points ("积分") plus a wallet breakdown
//	mistral        a monthly USD allowance per key (two budgets)
//
// So the summary now reports a RealmRow per channel, each carrying the unit it
// actually measures, and the panel renders the row with that unit instead of
// pretending everything is credits. A channel with no balance endpoint reports
// balance_known=false and the panel prints "—" rather than a misleading 0.

// RealmRow is one channel's aggregated state for the accounts page.
type RealmRow struct {
	Realm string `json:"realm"`
	// Label is the display name ("WorkBuddy 国际版", "Mistral", …).
	Label string `json:"label"`
	// Unit names what the number means: "积分" / "积分（签到）" / "USD 额度".
	Unit string `json:"unit"`
	// BalanceKnown is false when the channel has no balance source at all
	// (CodeArts). The panel shows "—" instead of a zero that looks spent.
	BalanceKnown bool    `json:"balance_known"`
	Remain       float64 `json:"remain"`
	Available    float64 `json:"available"`
	Expiring7d   float64 `json:"expiring_7d"`
	TodayUsed    float64 `json:"today_used"`
	Total        int     `json:"total"`
	Ready        int     `json:"ready"`
	Zero         int     `json:"zero"`
	Keys         int     `json:"keys"`
	// Exhausted counts keys whose balance is known and gone.
	Exhausted int `json:"exhausted"`
	// Mistral carries the two-budget breakdown for that channel only.
	Mistral *MistralRealmDetail `json:"mistral,omitempty"`
}

// MistralRealmDetail is the per-scope split the accounts page needs to show
// "Vibe $300 has $120 left, direct $30 is spent" without a second request.
type MistralRealmDetail struct {
	Scopes       []MistralScopeRow `json:"scopes"`
	Preferred    string            `json:"preferred"`
	AllExhausted bool              `json:"all_exhausted"`
	RefreshAt    int64             `json:"refresh_at"`
}

// MistralScopeRow is one budget's aggregate.
type MistralScopeRow struct {
	Scope     string  `json:"scope"`
	Label     string  `json:"label"`
	Keys      int     `json:"keys"`
	Ready     int     `json:"ready"`
	Exhausted int     `json:"exhausted"`
	FaceUSD   float64 `json:"face_usd"`
	SpentUSD  float64 `json:"spent_usd"`
	LeftUSD   float64 `json:"left_usd"`
}

// realmUnit is the wording each channel's number deserves.
func realmUnit(r string) string {
	switch {
	case realm.IsMistral(r), realm.IsCustom(r):
		return "USD 额度"
	case realm.IsCodeArts(r):
		return "积分（签到）"
	}
	return "积分"
}

// realmOrder is the display order: the two WorkBuddy exits first, then the
// channels that only appear when the operator has keys for them.
var realmOrder = []string{realm.Intl, realm.CN, realm.CodeArts, realm.Raccoon, realm.Mistral}

// buildRealmRows aggregates one row per channel that actually holds a key, so a
// deployment without CodeArts keys does not grow an empty card.
func (a *Accounts) buildRealmRows(now time.Time, keysByRealm map[string]int) []RealmRow {
	type acc struct {
		row      RealmRow
		seen     bool
		creditOK bool
	}
	rows := map[string]*acc{}
	get := func(r string) *acc {
		if rows[r] == nil {
			rows[r] = &acc{row: RealmRow{
				Realm: r, Label: realmLabelFor(r), Unit: realmUnit(r), Keys: keysByRealm[r],
			}}
		}
		return rows[r]
	}
	for _, account := range a.Pool.All() {
		if account == nil {
			continue
		}
		rec := account.Record()
		row := get(rec.Realm).row
		st := account.State(now)
		row.Total++
		if st == pool.StatusReady {
			row.Ready++
		}
		d := a.Today.Get(account.UID)
		row.TodayUsed += d.Credit
		switch {
		case realm.IsMistral(rec.Realm):
			// The mistral budget is a USD allowance, not a credit balance: the
			// number below is the sum of what is left of every key's own
			// allowance, and the detail carries the per-scope split.
			budget := mistralBudgetView(rec, now)
			if budget == nil {
				break
			}
			left, _ := budget["left_usd"].(float64)
			face, _ := budget["face_usd"].(float64)
			spent, _ := budget["spent_usd"].(float64)
			row.BalanceKnown = true
			row.Remain += left
			row.Available += left
			if budget["exhausted"] == true {
				row.Zero++
			}
			if row.Mistral == nil {
				// Always seed both Mistral budgets in canonical order (Vibe $300
				// then 直连 $30) so the channel card renders two progress bars
				// even when one budget currently has 0 keys.
				row.Mistral = &MistralRealmDetail{
					Scopes: []MistralScopeRow{
						{Scope: mistral.ScopeVibe, Label: mistral.ScopeLabel(mistral.ScopeVibe)},
						{Scope: mistral.ScopeStudio, Label: mistral.ScopeLabel(mistral.ScopeStudio)},
					},
					RefreshAt: mistralMonthStart(now).Unix(),
				}
			}
			scope := mistral.ScopeOfRecord(rec)
			var target *MistralScopeRow
			for i := range row.Mistral.Scopes {
				if row.Mistral.Scopes[i].Scope == scope {
					target = &row.Mistral.Scopes[i]
				}
			}
			if target == nil {
				row.Mistral.Scopes = append(row.Mistral.Scopes, MistralScopeRow{
					Scope: scope, Label: mistral.ScopeLabel(scope),
				})
				target = &row.Mistral.Scopes[len(row.Mistral.Scopes)-1]
			}
			target.Keys++
			target.FaceUSD += face
			target.SpentUSD += spent
			target.LeftUSD += left
			if left <= 0 {
				target.Exhausted++
			} else if st == pool.StatusReady {
				target.Ready++
			}
		case realm.IsCodeArts(rec.Realm):
			// CodeArts has no balance endpoint: the check-in result is the only
			// figure, so it is reported as "today earned", never as a balance.
			if d.Credit > 0 {
				row.Remain += d.Credit
			}
		default:
			remain, known := account.CreditRemain()
			if !known {
				break
			}
			row.BalanceKnown = true
			row.Remain += remain
			if st == pool.StatusReady {
				row.Available += remain
			}
			if remain <= 0 {
				row.Zero++
			}
			if exp := account.CreditExpiringWithin(7); exp > 0 {
				row.Expiring7d += exp
			}
		}
		rows[rec.Realm].row = row
		rows[rec.Realm].seen = true
	}
	out := make([]RealmRow, 0, len(rows))
	for _, r := range realmOrder {
		if rows[r] != nil && rows[r].seen {
			row := rows[r].row
			finalizeMistralRealmRow(&row)
			// The mistral row reports USD: label the zeros honestly rather
			// than printing "0 积分" for a channel that never had credits.
			out = append(out, row)
		}
	}
	// A channel the version does not know about yet keeps its raw key instead
	// of disappearing from the page.
	for r, v := range rows {
		if !v.seen {
			continue
		}
		known := false
		for _, o := range realmOrder {
			known = known || o == r
		}
		if !known {
			row := v.row
			if realm.IsCustom(row.Realm) && row.BalanceKnown {
				row.Remain = round2(row.Remain)
				row.Available = round2(row.Available)
			}
			out = append(out, row)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := realmIndex(out[i].Realm), realmIndex(out[j].Realm)
		if ri != rj {
			return ri < rj
		}
		return out[i].Realm < out[j].Realm
	})
	return out
}

func realmIndex(r string) int {
	for i, o := range realmOrder {
		if o == r {
			return i
		}
	}
	return len(realmOrder)
}

func finalizeMistralRealmRow(row *RealmRow) {
	if row == nil || row.Mistral == nil {
		return
	}
	row.Remain = round2(row.Remain)
	row.Available = round2(row.Available)
	preferred := ""
	anyReady := false
	for i := range row.Mistral.Scopes {
		s := &row.Mistral.Scopes[i]
		s.FaceUSD = round2(s.FaceUSD)
		s.SpentUSD = round2(s.SpentUSD)
		s.LeftUSD = round2(s.LeftUSD)
		if s.Ready > 0 {
			anyReady = true
			if preferred == "" {
				preferred = s.Scope
			}
		}
	}
	row.Mistral.Preferred = preferred
	row.Mistral.AllExhausted = row.Total > 0 && !anyReady && row.Zero > 0 && row.Remain <= 0
}

// realmKeys counts the API keys bound to each channel, for the "N 个 Key" tag.
func (a *Accounts) realmKeys() map[string]int {
	out := map[string]int{}
	if a.Store == nil {
		return out
	}
	for _, k := range a.Store.APIKeys(false) {
		if k.Realm != "" {
			out[k.Realm]++
		}
	}
	return out
}
