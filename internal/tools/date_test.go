package tools

import (
	"context"
	"strings"
	"testing"
)

func TestDateTool(t *testing.T) {
	cases := []struct{ args, want string }{
		{`{"operation":"convert","date":"2026-03-15","timezone":"UTC"}`, "Timestamp Unix (secondes) : 1773532800"},
		{`{"operation":"convert","date":"2026-03-15","timezone":"UTC"}`, "dimanche"},
		{`{"operation":"convert","date":"1773532800","timezone":"UTC"}`, "2026-03-15T00:00:00Z"},
		{`{"operation":"convert","date":"1773532800000","timezone":"UTC"}`, "2026-03-15T00:00:00Z"},
		{`{"operation":"convert","date":"15/03/2026 10:30","timezone":"Europe/Paris"}`, "2026-03-15T10:30:00+01:00"},
		{`{"operation":"add","date":"2024-01-31","months":1,"timezone":"UTC"}`, "2024-03-02"},
		{`{"operation":"add","date":"2026-03-15","days":-15,"timezone":"UTC"}`, "2026-02-28"},
		{`{"operation":"diff","date":"2026-01-01","date2":"2026-03-15 12:00","timezone":"UTC"}`, "0 an(s), 2 mois, 14 jour(s), 12 h"},
		{`{"operation":"diff","date":"2026-01-01","date2":"2025-12-31","timezone":"UTC"}`, "Total jours : -1.00"},
		{`{"operation":"now"}`, "ISO 8601"},
	}
	for _, c := range cases {
		got, err := (&DateTool{}).Call(context.Background(), c.args)
		if err != nil || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, err %v; want %q", c.args, got, err, c.want)
		}
	}
	for _, bad := range []string{`{}`, `{"operation":"x"}`, `{"operation":"convert"}`, `{"operation":"convert","date":"nope"}`, `{"operation":"add"}`, `{"operation":"now","timezone":"Mars/Base"}`} {
		if _, err := (&DateTool{}).Call(context.Background(), bad); err == nil {
			t.Errorf("%s: erreur attendue", bad)
		}
	}
}
