package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

func (app *App) supervisorBase() string {
	b := strings.TrimRight(strings.TrimSpace(app.supervisorBaseURL), "/")
	if b == "" {
		return "http://supervisor"
	}
	return b
}

func (app *App) pushHASensor() {
	token := os.Getenv("SUPERVISOR_TOKEN")
	if token == "" {
		return
	}

	items, err := loadActiveList(app.db, DefaultHouseholdID)
	if err != nil {
		return
	}
	analytics, _ := computeMarketIntelligence(app.db, DefaultHouseholdID, nowBRT())

	var pendingNames []string
	var checkedCount int
	var cartTotal float64
	onList := make(map[string]bool)
	for _, it := range items {
		onList[it.ItemID] = true
		if it.Checked {
			checkedCount++
			cartTotal = round2(cartTotal + it.PaidTotalPrice)
		} else {
			pendingNames = append(pendingNames, it.Name)
		}
	}

	var dueNames []string
	for _, c := range analytics.CatalogForecast {
		if !onList[c.ID] && (c.ReplenishStatus == "overdue" || c.ReplenishStatus == "soon") {
			dueNames = append(dueNames, c.Name)
		}
	}

	body := map[string]interface{}{
		"state": len(pendingNames),
		"attributes": map[string]interface{}{
			"friendly_name":          "Lista de Compras Inteligente",
			"icon":                   "mdi:cart-check",
			"unit_of_measurement":    "itens",
			"itens_pendentes":        pendingNames,
			"no_carrinho":            checkedCount,
			"total_carrinho_brl":     cartTotal,
			"itens_para_repor_count": len(dueNames),
			"itens_para_repor":       dueNames,
			"gasto_mes_brl":          analytics.MonthSpendBRL,
			"projecao_anual_brl":     analytics.AnnualForecastBRL,
			"melhor_mercado":         analytics.BestStore,
			"melhor_dia_semana":      analytics.BestWeekday,
			"updated_at":             nowBRT().Format(time.RFC3339),
			"version":                AppVersion,
			"public_https_url":       app.getPublicURL(),
		},
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	req, err := http.NewRequest("POST", app.supervisorBase()+"/core/api/states/sensor.lista_compras_status", bytes.NewBuffer(raw))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

func (app *App) sendHerbieMessage(message string) (string, error) {
	return app.sendHerbieMessageToTarget("", message)
}

func (app *App) sendHerbieMessageToTarget(targetOverride, message string) (string, error) {
	target := strings.TrimSpace(targetOverride)
	if target == "" {
		target = strings.TrimSpace(app.herbieTarget)
	}
	if target == "" {
		target = "todos"
	}
	payload, err := json.Marshal(map[string]string{
		"message": message,
		"target":  target,
	})
	if err != nil {
		return "", err
	}

	postJSON := func(endpoint, bearer string, timeout time.Duration) (int, error) {
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		client := &http.Client{Timeout: timeout}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}

	var errs []string
	if customURL := strings.TrimSpace(app.herbieAPIURL); customURL != "" {
		code, err := postJSON(customURL, "", 6*time.Second)
		if err == nil && code >= 200 && code < 300 {
			return "herbie_api_url", nil
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("herbie_api_url: %v", err))
		} else {
			errs = append(errs, fmt.Sprintf("herbie_api_url: HTTP %d", code))
		}
	}

	token := os.Getenv("SUPERVISOR_TOKEN")
	if token != "" {
		haEndpoint := app.supervisorBase() + "/core/api/services/rest_command/iabot_telegram"
		code, err := postJSON(haEndpoint, token, 8*time.Second)
		if err == nil && code >= 200 && code < 300 {
			return "ha_rest_command", nil
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("ha_rest_command: %v", err))
		} else {
			errs = append(errs, fmt.Sprintf("ha_rest_command: HTTP %d", code))
		}

		for _, ep := range []string{
			"http://172.30.32.1:8099/api/send_telegram",
			"http://host.docker.internal:8099/api/send_telegram",
			"http://127.0.0.1:8099/api/send_telegram",
		} {
			code, err := postJSON(ep, "", 3*time.Second)
			if err == nil && code >= 200 && code < 300 {
				return ep, nil
			}
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", ep, err))
			} else {
				errs = append(errs, fmt.Sprintf("%s: HTTP %d", ep, code))
			}
		}
	}

	if len(errs) == 0 {
		return "", fmt.Errorf("Herbie/HA não disponível neste ambiente")
	}
	return "", fmt.Errorf("falha ao enviar para Herbie (%s)", strings.Join(errs, "; "))
}

func (app *App) notifyHerbieNewURL(publicURL string, force bool) (string, error) {
	publicURL = strings.TrimSpace(publicURL)
	if publicURL == "" {
		return "", fmt.Errorf("URL pública vazia")
	}
	if !force && !app.notifyHerbieURL {
		return "", nil
	}

	if !force {
		app.tunnelMu.RLock()
		already := app.lastNotifiedURL == publicURL
		app.tunnelMu.RUnlock()
		if already {
			return "", nil
		}
	}

	msg := fmt.Sprintf(
		"🛒 **SmartCart — Novo Link de Acesso**\n\nO link HTTPS externo foi atualizado:\n%s\n\nUse este endereço no celular fora de casa para abrir a lista e ler QR Codes de notas fiscais.",
		publicURL,
	)

	var waits []time.Duration
	if force {
		waits = []time.Duration{0}
	} else {
		waits = []time.Duration{0, 5 * time.Second, 15 * time.Second}
	}

	var lastErr error
	for attempt, wait := range waits {
		if wait > 0 {
			time.Sleep(wait)
		}
		if !force && app.getPublicURL() != publicURL {
			// A newer URL replaced this one while waiting
			return "", nil
		}
		ch, err := app.sendHerbieMessage(msg)
		if err == nil {
			app.tunnelMu.Lock()
			app.lastNotifiedURL = publicURL
			app.tunnelMu.Unlock()
			log.Printf("SmartCart: link público enviado via Herbie (%s): %s", ch, publicURL)
			writeAuditLog(app.db, DefaultHouseholdID, "Sistema", "TUNNEL_URL_NOTIFIED", fmt.Sprintf("Via %s: %s", ch, publicURL))
			return ch, nil
		}
		lastErr = err
		if !force {
			log.Printf("SmartCart: tentativa %d de avisar Herbie falhou: %v", attempt+1, err)
		}
	}
	return "", lastErr
}

func (app *App) notifyAdminFeedback(kind, userDisplay, contact, platform, message string) {
	label := "🐛 Bug Reportado"
	if kind == "idea" {
		label = "💡 Sugestão de Melhoria"
	}
	sender := strings.TrimSpace(userDisplay)
	if sender == "" {
		sender = "Anônimo"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🛒 **SmartCart v%s — %s**\n\n", AppVersion, label)
	fmt.Fprintf(&b, "👤 **De:** %s\n", sender)
	if p := strings.TrimSpace(platform); p != "" {
		fmt.Fprintf(&b, "📱 **Plataforma:** %s\n", p)
	}
	if c := strings.TrimSpace(contact); c != "" {
		fmt.Fprintf(&b, "📬 **Contato:** %s\n", c)
	}
	fmt.Fprintf(&b, "\n%s", strings.TrimSpace(message))
	if _, err := app.sendHerbieMessageToTarget("admin", b.String()); err != nil {
		log.Printf("SmartCart: aviso de feedback via Herbie (admin) não enviado: %v", err)
	}
}

func (app *App) handleNotifyHerbieTunnel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if ctx.HouseholdID != DefaultHouseholdID {
		writeErr(w, http.StatusForbidden, "Notificação via Herbie disponível apenas para a Casa Principal.")
		return
	}
	u := app.getPublicURL()
	if u == "" {
		writeErr(w, http.StatusBadRequest, "Túnel público ainda não está ativo.")
		return
	}
	ch, err := app.notifyHerbieNewURL(u, true)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "ok",
		"channel": ch,
		"url":     u,
	})
}
