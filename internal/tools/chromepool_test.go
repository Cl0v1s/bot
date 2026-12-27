package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSharedChrome(t *testing.T) {
	bin := findChromeBinary()
	if bin == "" || testing.Short() {
		t.Skip("pas de Chromium")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/data":
			w.Header().Set("Cache-Control", "no-store")
			time.Sleep(2 * time.Second)
			fmt.Fprint(w, "données tardives")
		case "/xhr":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<body><p id=o>vide</p><script>fetch("/data?"+Math.random()).then(r=>r.text()).then(t=>o.textContent=t)</script></body>`)
		case "/js":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<body><script>setTimeout(()=>location="/static",300)</script></body>`)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<body>page statique</body>")
		}
	}))
	defer srv.Close()
	defer closeIdleChrome()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	get := func(path, want string) {
		start := time.Now()
		res, err := fetchWithChromeCDP(ctx, bin, srv.URL+path, 0)
		t.Logf("%s : %v", path, time.Since(start))
		if err != nil || !strings.Contains(res.html, want) {
			t.Errorf("%s : err=%v html=%q", path, err, res.html)
		}
	}
	get("/static", "page statique")
	first := chromes.cur
	get("/static", "page statique")
	get("/js", "page statique")

	start := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); get("/xhr", "données tardives") }()
	}
	wg.Wait()
	if d := time.Since(start); d > 8*time.Second {
		t.Errorf("4 chargements non parallèles : %v", d)
	}
	if chromes.cur != first {
		t.Error("Chrome relancé au lieu d'être réutilisé")
	}
	closeIdleChrome()
	if chromes.cur != nil {
		t.Error("Chrome non fermé")
	}
	get("/static", "page statique") // relance après arrêt
}
