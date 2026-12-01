package pool

import (
	"fmt"
	"testing"

	"wb2api/internal/realm"
	"wb2api/internal/store/accounts"
)

func TestPoolRealmAccountsFiltersWithoutScanningOtherRealms(t *testing.T) {
	recs := make([]*accounts.Record, 0, 603)
	for i := 0; i < 600; i++ {
		recs = append(recs, &accounts.Record{
			UID:     fmt.Sprintf("rc-%04d", i),
			Realm:   realm.Raccoon,
			Enabled: true,
		})
	}
	for i := 0; i < 3; i++ {
		recs = append(recs, &accounts.Record{
			UID:     fmt.Sprintf("ms-%04d", i),
			Realm:   realm.Mistral,
			Enabled: true,
		})
	}
	p := New(recs)
	got := p.RealmAccounts(realm.Mistral)
	if len(got) != 3 {
		t.Fatalf("RealmAccounts(mistral) = %d, want 3", len(got))
	}
	for _, a := range got {
		if a.Realm != realm.Mistral {
			t.Fatalf("unexpected realm %q in RealmAccounts(mistral)", a.Realm)
		}
	}
	if len(p.RealmAccounts(realm.CodeArts)) != 0 {
		t.Fatalf("expected 0 codearts accounts")
	}
	var nilPool *Pool
	if nilPool.RealmAccounts(realm.Mistral) != nil {
		t.Fatalf("nil pool should return nil")
	}
}

func BenchmarkPoolRealmAccountsVsAll(b *testing.B) {
	recs := make([]*accounts.Record, 0, 641)
	for i := 0; i < 640; i++ {
		recs = append(recs, &accounts.Record{UID: fmt.Sprintf("rc-%04d", i), Realm: realm.Raccoon, Enabled: true})
	}
	recs = append(recs, &accounts.Record{UID: "ms-0001", Realm: realm.Mistral, Enabled: true})
	p := New(recs)

	b.Run("RealmAccounts", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			n := 0
			for _, a := range p.RealmAccounts(realm.Mistral) {
				if a != nil {
					n++
				}
			}
			if n != 1 {
				b.Fatal(n)
			}
		}
	})
	b.Run("AllFilter", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			n := 0
			for _, a := range p.All() {
				if a != nil && realm.IsMistral(a.Realm) {
					n++
				}
			}
			if n != 1 {
				b.Fatal(n)
			}
		}
	})
}
