package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const smartCartPublicURLPath = "/share/smartcart_public_url.txt"

var reTryCloudflare = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

func (app *App) urlFilePath() string {
	if p := strings.TrimSpace(app.publicURLFilePath); p != "" {
		return p
	}
	return smartCartPublicURLPath
}

func (app *App) preloadLastNotifiedURL() {
	raw, err := os.ReadFile(app.urlFilePath())
	if err != nil {
		return
	}
	existing := strings.TrimRight(strings.TrimSpace(string(raw)), "/")
	if strings.HasPrefix(existing, "https://") || strings.HasPrefix(existing, "http://") {
		app.tunnelMu.Lock()
		app.lastNotifiedURL = existing
		app.tunnelMu.Unlock()
	}
}

func (app *App) initPublicURL() {
	if u := strings.TrimRight(strings.TrimSpace(app.fixedPublicURL), "/"); u != "" {
		app.setPublicURL(u)
	}
}

func (app *App) getPublicURL() string {
	app.tunnelMu.RLock()
	defer app.tunnelMu.RUnlock()
	return app.publicURL
}

func (app *App) setPublicURL(u string) {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	app.tunnelMu.Lock()
	changed := app.publicURL != u
	app.publicURL = u
	app.tunnelMu.Unlock()

	if changed && u != "" {
		p := app.urlFilePath()
		dir := filepath.Dir(p)
		if dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0755)
		}
		_ = os.WriteFile(p, []byte(u+"\n"), 0644)
		log.Printf("SmartCart túnel HTTPS ativo: %s", u)
		go app.pushHASensor()
		go app.notifyHerbieNewURL(u, false)
	}
}

func (app *App) startCloudflareTunnel(ctx context.Context, port string) {
	if u := strings.TrimSpace(app.fixedPublicURL); u != "" {
		log.Printf("SmartCart: URL pública fixa configurada (%s); quick tunnel trycloudflare desativado.", u)
		return
	}
	if os.Getenv("SMARTCART_DISABLE_TUNNEL") == "1" {
		log.Printf("SmartCart: SMARTCART_DISABLE_TUNNEL=1; quick tunnel desativado.")
		return
	}
	if _, err := os.Stat("/usr/bin/cloudflared"); err != nil {
		return
	}
	if strings.TrimSpace(port) == "" {
		port = "8096"
	}

	target := "http://127.0.0.1:" + port
	for ctx.Err() == nil {
		cmd := exec.CommandContext(ctx, "/usr/bin/cloudflared", "tunnel", "--url", target, "--no-autoupdate")
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		cmd.Stderr = pw

		if err := cmd.Start(); err != nil {
			_ = pw.Close()
			_ = pr.Close()
			log.Printf("Falha ao iniciar cloudflared: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Second):
				continue
			}
		}

		go func() {
			sc := bufio.NewScanner(pr)
			for sc.Scan() {
				line := sc.Text()
				if m := reTryCloudflare.FindString(line); m != "" {
					app.setPublicURL(m)
				}
			}
			_ = pr.Close()
		}()

		err := cmd.Wait()
		_ = pw.Close()
		if ctx.Err() != nil {
			return
		}
		log.Printf("cloudflared encerrou (%v). Reiniciando em 10s...", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
	}
}
