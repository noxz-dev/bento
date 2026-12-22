// Command frontend serves one static page. It reads the address of the API when
// it starts, so the same image works in every environment.
package main

import (
	"bytes"
	"context"
	_ "embed"
	"html/template"
	"net/http"
	"strings"

	"shop.example/kit"
)

//go:embed VERSION
var version string

//go:embed index.html
var index string

func main() {
	version = strings.TrimSpace(version)
	kit.Main("frontend", version, func(ctx context.Context) error {
		var page bytes.Buffer
		err := template.Must(template.New("").Parse(index)).Execute(&page, map[string]string{
			"API": strings.TrimSuffix(kit.Env("API_URL"), "/"), "Version": version,
		})
		if err != nil {
			return err
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", kit.Healthy)
		mux.HandleFunc("GET /version", kit.Version("frontend", version))
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write(page.Bytes())
		})
		return kit.Serve(ctx, mux, nil)
	})
}
