package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const sessionCookieName = "smartcart_session"

var reValidUsername = regexp.MustCompile(`^[a-z0-9._-]{3,32}$`)

type AuthContext struct {
	Authenticated   bool   `json:"authenticated"`
	UserID          string `json:"user_id"`
	Username        string `json:"username"`
	DisplayName     string `json:"display_name"`
	HouseholdID     string `json:"household_id"`
	HouseholdName   string `json:"household_name"`
	Role            string `json:"role"`
	Status          string `json:"status"`
	ViaIngress      bool   `json:"via_ingress"`
	ViaAPIKey       bool   `json:"via_api_key"`
	TermsVersion    string `json:"terms_version,omitempty"`
	TermsAcceptedAt string `json:"terms_accepted_at,omitempty"`
}

type rateLimiter struct {
	mu      sync.Mutex
	maxPerM int
	hits    map[string][]time.Time
}

func newRateLimiter(maxPerMin int) *rateLimiter {
	return &rateLimiter{
		maxPerM: maxPerMin,
		hits:    make(map[string][]time.Time),
	}
}

func (rl *rateLimiter) allow(ip string) bool {
	if rl.maxPerM <= 0 {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-1 * time.Minute)
	rl.mu.Lock()
	defer rl.mu.Unlock()

	var kept []time.Time
	for _, t := range rl.hits[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= rl.maxPerM {
		rl.hits[ip] = kept
		return false
	}
	rl.hits[ip] = append(kept, now)
	return true
}

func loadOrCreateInternalKey(preferredPath, fallbackPath string) string {
	paths := []string{preferredPath, fallbackPath}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if raw, err := os.ReadFile(p); err == nil {
			k := strings.TrimSpace(string(raw))
			if len(k) >= 32 {
				return k
			}
		}
	}
	var b [32]byte
	_, _ = rand.Read(b[:])
	key := hex.EncodeToString(b[:])
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		dir := filepath.Dir(p)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0700); err != nil {
				continue
			}
		}
		if err := os.WriteFile(p, []byte(key+"\n"), 0600); err == nil {
			return key
		}
	}
	return key
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]interface{}{
		"error": msg,
	})
}

func decodeJSONBodyWithLimit(w http.ResponseWriter, r *http.Request, dst interface{}, maxBytes int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil && err != io.EOF {
		return err
	}
	return nil
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	return decodeJSONBodyWithLimit(w, r, dst, 1<<20)
}

func isIngressRequest(app *App, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("X-Ingress-Path")) == "" {
		return false
	}
	ip := clientIP(r)
	if ip == "172.30.32.2" || ip == "::1" || (app.devIngress && (ip == "127.0.0.1" || ip == "")) {
		return true
	}
	return false
}

func (app *App) resolveAuth(r *http.Request) AuthContext {
	apiKey := strings.TrimSpace(r.Header.Get("X-API-Key"))
	if apiKey != "" && len(app.internalKey) > 0 && subtle.ConstantTimeCompare([]byte(apiKey), []byte(app.internalKey)) == 1 {
		return AuthContext{
			Authenticated: true,
			UserID:        "user_ha_owner",
			Username:      "herbie",
			DisplayName:   "Herbie (HA)",
			HouseholdID:   DefaultHouseholdID,
			HouseholdName: DefaultHouseholdName,
			Role:          "owner",
			Status:        "approved",
			ViaAPIKey:     true,
		}
	}

	if isIngressRequest(app, r) {
		disp := strings.TrimSpace(r.Header.Get("X-Remote-User-Display-Name"))
		if disp == "" {
			disp = strings.TrimSpace(r.Header.Get("X-Remote-User-Name"))
		}
		if disp == "" {
			disp = "Casa (HA)"
		}
		var hName string
		_ = app.db.QueryRow(`SELECT name FROM households WHERE id = ?`, DefaultHouseholdID).Scan(&hName)
		if hName == "" {
			hName = DefaultHouseholdName
		}
		return AuthContext{
			Authenticated: true,
			UserID:        "user_ha_owner",
			Username:      "ha_casa",
			DisplayName:   disp,
			HouseholdID:   DefaultHouseholdID,
			HouseholdName: hName,
			Role:          "owner",
			Status:        "approved",
			ViaIngress:    true,
			TermsVersion:  TermsVersion,
		}
	}

	token := ""
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		token = strings.TrimSpace(authHdr[7:])
	}
	if token == "" {
		if c, err := r.Cookie(sessionCookieName); err == nil {
			token = strings.TrimSpace(c.Value)
		}
	}
	if token == "" {
		return AuthContext{}
	}

	tokHash := hashToken(token)
	var userID, username, disp, termsVer, termsAt, activeHID, expStr string
	err := app.db.QueryRow(
		`SELECT u.id, u.username, u.display_name, u.terms_version, u.terms_accepted_at, s.active_household_id, s.expires_at
		 FROM sessions s
		 JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ?`,
		tokHash,
	).Scan(&userID, &username, &disp, &termsVer, &termsAt, &activeHID, &expStr)
	if err != nil {
		return AuthContext{}
	}
	expTime, err := time.Parse(time.RFC3339, expStr)
	if err != nil || time.Now().After(expTime) {
		_, _ = app.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, tokHash)
		return AuthContext{}
	}

	ctx := AuthContext{
		Authenticated:   true,
		UserID:          userID,
		Username:        username,
		DisplayName:     disp,
		TermsVersion:    termsVer,
		TermsAcceptedAt: termsAt,
	}

	rows, err := app.db.Query(
		`SELECT hm.household_id, h.name, hm.role, hm.status
		 FROM household_members hm
		 JOIN households h ON h.id = hm.household_id
		 WHERE hm.user_id = ?
		 ORDER BY CASE hm.status WHEN 'approved' THEN 0 WHEN 'pending' THEN 1 ELSE 2 END, hm.created_at ASC`,
		userID,
	)
	if err != nil {
		return ctx
	}
	defer rows.Close()

	type memRow struct {
		hid, hname, role, status string
	}
	var approved []memRow
	var firstPending *memRow
	for rows.Next() {
		var m memRow
		if err := rows.Scan(&m.hid, &m.hname, &m.role, &m.status); err == nil {
			if m.status == "approved" {
				approved = append(approved, m)
			} else if m.status == "pending" && firstPending == nil {
				cp := m
				firstPending = &cp
			}
		}
	}

	if len(approved) > 0 {
		chosen := approved[0]
		for _, m := range approved {
			if m.hid == activeHID {
				chosen = m
				break
			}
		}
		ctx.HouseholdID = chosen.hid
		ctx.HouseholdName = chosen.hname
		ctx.Role = chosen.role
		ctx.Status = "approved"
	} else if firstPending != nil {
		ctx.Status = "pending"
		ctx.Role = firstPending.role
		ctx.HouseholdName = firstPending.hname
	} else {
		ctx.Status = "revoked"
	}
	return ctx
}

func (app *App) requireApprovedHousehold(w http.ResponseWriter, r *http.Request) (AuthContext, bool) {
	ctx := app.resolveAuth(r)
	if !ctx.Authenticated {
		writeErr(w, http.StatusUnauthorized, "Autenticação necessária")
		return ctx, false
	}
	if ctx.Status != "approved" || ctx.HouseholdID == "" {
		msg := "Aguardando aprovação do responsável da Casa"
		if ctx.Status == "revoked" {
			msg = "Acesso revogado ou sem Casa ativa"
		}
		writeErr(w, http.StatusForbidden, msg)
		return ctx, false
	}
	return ctx, true
}

func (app *App) createSession(w http.ResponseWriter, userID, activeHouseholdID string) (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw[:])
	now := nowBRT()
	exp := now.Add(30 * 24 * time.Hour)

	if _, err := app.db.Exec(
		`INSERT INTO sessions (token_hash, user_id, active_household_id, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		hashToken(token), userID, activeHouseholdID, exp.Format(time.RFC3339), now.Format(time.RFC3339),
	); err != nil {
		return "", err
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	return token, nil
}

func (app *App) handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	if !app.authLimiter.allow(clientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "Muitas tentativas. Aguarde 1 minuto.")
		return
	}

	var req struct {
		Username      string `json:"username"`
		DisplayName   string `json:"display_name"`
		Password      string `json:"password"`
		AcceptTerms   bool   `json:"accept_terms"`
		InviteCode    string `json:"invite_code"`
		HouseholdName string `json:"household_name"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	username := strings.ToLower(strings.TrimSpace(req.Username))
	displayName := strings.TrimSpace(req.DisplayName)
	inviteCode := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	hName := strings.TrimSpace(req.HouseholdName)

	if !req.AcceptTerms {
		writeErr(w, http.StatusBadRequest, "É obrigatório aceitar os termos de privacidade (LGPD) para criar a conta.")
		return
	}
	if !reValidUsername.MatchString(username) {
		writeErr(w, http.StatusBadRequest, "Usuário deve ter 3 a 32 caracteres (a-z, 0-9, ., _, -).")
		return
	}
	if len([]rune(displayName)) < 2 {
		writeErr(w, http.StatusBadRequest, "Informe um nome ou apelido válido.")
		return
	}
	if len(req.Password) < 8 {
		writeErr(w, http.StatusBadRequest, "A senha deve ter pelo menos 8 caracteres.")
		return
	}

	var targetHouseholdID, targetHouseholdName string
	if inviteCode != "" {
		err := app.db.QueryRow(`SELECT id, name FROM households WHERE UPPER(invite_code) = ?`, inviteCode).Scan(&targetHouseholdID, &targetHouseholdName)
		if err != nil {
			writeErr(w, http.StatusNotFound, "Código de convite não encontrado.")
			return
		}
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), 12)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao proteger senha")
		return
	}

	userID := newID("usr")
	now := nowBRT().Format(time.RFC3339)

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro no banco")
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(
		`INSERT INTO users (id, username, display_name, password_hash, terms_version, terms_accepted_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		userID, username, displayName, string(hash), TermsVersion, now, now,
	); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeErr(w, http.StatusConflict, "Este nome de usuário já está em uso.")
			return
		}
		writeErr(w, http.StatusInternalServerError, "Erro ao criar usuário")
		return
	}

	activeHID := ""
	role := "owner"
	status := "approved"

	if inviteCode != "" {
		role = "member"
		status = "pending"
		if _, err := tx.Exec(
			`INSERT INTO household_members (household_id, user_id, role, status, created_at, approved_at)
			 VALUES (?, ?, 'member', 'pending', ?, '')`,
			targetHouseholdID, userID, now,
		); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao solicitar acesso")
			return
		}
	} else {
		if hName == "" {
			hName = "Casa de " + displayName
		}
		targetHouseholdID = newID("hs")
		targetHouseholdName = hName
		activeHID = targetHouseholdID
		if _, err := tx.Exec(
			`INSERT INTO households (id, name, invite_code, created_by, created_at) VALUES (?, ?, ?, ?, ?)`,
			targetHouseholdID, targetHouseholdName, newInviteCode(), userID, now,
		); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao criar Casa")
			return
		}
		if _, err := tx.Exec(
			`INSERT INTO household_members (household_id, user_id, role, status, created_at, approved_at)
			 VALUES (?, ?, 'owner', 'approved', ?, ?)`,
			targetHouseholdID, userID, now, now,
		); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao vincular Casa")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao salvar cadastro")
		return
	}

	if status == "pending" {
		writeAuditLog(app.db, targetHouseholdID, displayName, "ACCESS_REQUEST", fmt.Sprintf("Usuário @%s solicitou acesso via convite", username))
	} else {
		writeAuditLog(app.db, targetHouseholdID, displayName, "HOUSEHOLD_CREATE", fmt.Sprintf("Casa '%s' criada por @%s", targetHouseholdName, username))
	}

	tok, err := app.createSession(w, userID, activeHID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao criar sessão")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"status":         status,
		"role":           role,
		"token":          tok,
		"household_id":   targetHouseholdID,
		"household_name": targetHouseholdName,
		"message": func() string {
			if status == "pending" {
				return fmt.Sprintf("Cadastro criado! Solicitação enviada para '%s' — aguarde a aprovação do responsável.", targetHouseholdName)
			}
			return fmt.Sprintf("Conta e Casa '%s' criadas com sucesso!", targetHouseholdName)
		}(),
	})
}

func (app *App) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	if !app.authLimiter.allow(clientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "Muitas tentativas de login. Aguarde 1 minuto.")
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	username := strings.ToLower(strings.TrimSpace(req.Username))
	if username == "" || req.Password == "" {
		writeErr(w, http.StatusBadRequest, "Informe usuário e senha.")
		return
	}

	var userID, displayName, pwHash string
	err := app.db.QueryRow(
		`SELECT id, display_name, password_hash FROM users WHERE username = ?`,
		username,
	).Scan(&userID, &displayName, &pwHash)
	if err != nil || strings.HasPrefix(pwHash, "!") || bcrypt.CompareHashAndPassword([]byte(pwHash), []byte(req.Password)) != nil {
		writeErr(w, http.StatusUnauthorized, "Usuário ou senha inválidos.")
		return
	}

	var activeHID string
	_ = app.db.QueryRow(
		`SELECT household_id FROM household_members WHERE user_id = ? AND status = 'approved' ORDER BY created_at ASC LIMIT 1`,
		userID,
	).Scan(&activeHID)

	tok, err := app.createSession(w, userID, activeHID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao criar sessão")
		return
	}
	if activeHID != "" {
		writeAuditLog(app.db, activeHID, displayName, "LOGIN", fmt.Sprintf("@%s entrou", username))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ok",
		"token":  tok,
	})
}

func (app *App) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	token := ""
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		token = strings.TrimSpace(authHdr[7:])
	}
	if token == "" {
		if c, err := r.Cookie(sessionCookieName); err == nil {
			token = strings.TrimSpace(c.Value)
		}
	}
	if token != "" {
		_, _ = app.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hashToken(token))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok"})
}

func (app *App) handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx := app.resolveAuth(r)
	if !ctx.Authenticated {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"authenticated": false,
			"terms_version": TermsVersion,
		})
		return
	}

	type membershipView struct {
		HouseholdID   string `json:"household_id"`
		HouseholdName string `json:"household_name"`
		Role          string `json:"role"`
		Status        string `json:"status"`
		InviteCode    string `json:"invite_code,omitempty"`
	}
	var memberships []membershipView
	rows, err := app.db.Query(
		`SELECT hm.household_id, h.name, hm.role, hm.status, h.invite_code
		 FROM household_members hm
		 JOIN households h ON h.id = hm.household_id
		 WHERE hm.user_id = ?
		 ORDER BY hm.created_at ASC`,
		ctx.UserID,
	)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var m membershipView
			var code string
			if err := rows.Scan(&m.HouseholdID, &m.HouseholdName, &m.Role, &m.Status, &code); err == nil {
				if m.Status == "approved" {
					m.InviteCode = code
				}
				memberships = append(memberships, m)
			}
		}
	}

	gKey, gSource, gMasked := app.resolveHouseholdGeminiKey(ctx.HouseholdID)
	resp := map[string]interface{}{
		"authenticated":         true,
		"app_version":           AppVersion,
		"user":                  ctx,
		"memberships":           memberships,
		"terms_version":         TermsVersion,
		"can_view_audit":        ctx.ViaIngress,
		"gemini_enabled":        gKey != "",
		"gemini_source":         gSource,
		"herbie_notify_enabled": app.notifyHerbieURL && ctx.HouseholdID == DefaultHouseholdID,
		"is_instance_owner":     ctx.Status == "approved" && ctx.HouseholdID == DefaultHouseholdID && ctx.Role == "owner",
		"public_https_url": func() string {
			if ctx.Status == "approved" {
				return app.getPublicURL()
			}
			return ""
		}(),
	}
	if ctx.Role == "owner" && gMasked != "" {
		resp["gemini_key_masked"] = gMasked
	}
	if ctx.ViaIngress && ctx.HouseholdID == DefaultHouseholdID {
		iabotAvail, iabotName := app.detectIABoTStatus()
		resp["is_addon_ingress"] = true
		resp["iabot_available"] = iabotAvail
		resp["iabot_name"] = iabotName
		resp["herbie_notify_enabled"] = app.notifyHerbieURL && iabotAvail
	} else {
		resp["is_addon_ingress"] = false
		resp["iabot_available"] = false
		resp["iabot_name"] = ""
		resp["herbie_notify_enabled"] = false
	}

	if ctx.Status == "approved" && ctx.HouseholdID != "" {
		var code string
		_ = app.db.QueryRow(`SELECT invite_code FROM households WHERE id = ?`, ctx.HouseholdID).Scan(&code)
		resp["invite_code"] = code

		type memberInfo struct {
			UserID      string `json:"user_id"`
			Username    string `json:"username"`
			DisplayName string `json:"display_name"`
			Role        string `json:"role"`
			Status      string `json:"status"`
			CreatedAt   string `json:"created_at"`
		}
		var members []memberInfo
		var pending []memberInfo
		mRows, err := app.db.Query(
			`SELECT hm.user_id, u.username, u.display_name, hm.role, hm.status, hm.created_at
			 FROM household_members hm
			 JOIN users u ON u.id = hm.user_id
			 WHERE hm.household_id = ?
			 ORDER BY hm.created_at ASC`,
			ctx.HouseholdID,
		)
		if err == nil {
			defer mRows.Close()
			for mRows.Next() {
				var mi memberInfo
				if err := mRows.Scan(&mi.UserID, &mi.Username, &mi.DisplayName, &mi.Role, &mi.Status, &mi.CreatedAt); err == nil {
					members = append(members, mi)
					if mi.Status == "pending" {
						pending = append(pending, mi)
					}
				}
			}
		}
		resp["members"] = members
		if ctx.Role == "owner" {
			resp["pending_requests"] = pending
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (app *App) handleAuditLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if !ctx.ViaIngress && !ctx.ViaAPIKey {
		writeErr(w, http.StatusForbidden, "Auditoria disponível somente pelo Home Assistant.")
		return
	}

	type auditItem struct {
		UserName  string `json:"user_name"`
		Action    string `json:"action"`
		Details   string `json:"details"`
		CreatedAt string `json:"created_at"`
	}
	var audits []auditItem
	aRows, err := app.db.Query(
		`SELECT user_name, action, details, created_at FROM audit_logs WHERE household_id = ? ORDER BY id DESC LIMIT 50`,
		ctx.HouseholdID,
	)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao consultar auditoria")
		return
	}
	defer aRows.Close()
	for aRows.Next() {
		var ai auditItem
		if err := aRows.Scan(&ai.UserName, &ai.Action, &ai.Details, &ai.CreatedAt); err == nil {
			audits = append(audits, ai)
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"audit_logs": audits,
	})
}

func (app *App) handleJoinHousehold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx := app.resolveAuth(r)
	if !ctx.Authenticated {
		writeErr(w, http.StatusUnauthorized, "Autenticação necessária")
		return
	}
	var req struct {
		InviteCode string `json:"invite_code"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.InviteCode))
	if code == "" {
		writeErr(w, http.StatusBadRequest, "Informe o código de convite.")
		return
	}
	var hid, hname string
	if err := app.db.QueryRow(`SELECT id, name FROM households WHERE UPPER(invite_code) = ?`, code).Scan(&hid, &hname); err != nil {
		writeErr(w, http.StatusNotFound, "Código de convite inválido.")
		return
	}

	now := nowBRT().Format(time.RFC3339)
	if _, err := app.db.Exec(
		`INSERT INTO household_members (household_id, user_id, role, status, created_at, approved_at)
		 VALUES (?, ?, 'member', 'pending', ?, '')
		 ON CONFLICT(household_id, user_id) DO UPDATE SET status = CASE WHEN household_members.status = 'approved' THEN 'approved' ELSE 'pending' END`,
		hid, ctx.UserID, now,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao solicitar acesso")
		return
	}
	writeAuditLog(app.db, hid, ctx.DisplayName, "ACCESS_REQUEST", "Solicitação de ingresso na Casa via código")
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":         "pending",
		"household_name": hname,
		"message":        fmt.Sprintf("Solicitação enviada para '%s'. Aguarde aprovação do responsável.", hname),
	})
}

func (app *App) handleSwitchHousehold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx := app.resolveAuth(r)
	if !ctx.Authenticated {
		writeErr(w, http.StatusUnauthorized, "Autenticação necessária")
		return
	}
	var req struct {
		HouseholdID string `json:"household_id"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	var status string
	err := app.db.QueryRow(
		`SELECT status FROM household_members WHERE household_id = ? AND user_id = ?`,
		strings.TrimSpace(req.HouseholdID), ctx.UserID,
	).Scan(&status)
	if err != nil || status != "approved" {
		writeErr(w, http.StatusForbidden, "Sem permissão aprovada nesta Casa.")
		return
	}

	token := ""
	authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
		token = strings.TrimSpace(authHdr[7:])
	} else if c, err := r.Cookie(sessionCookieName); err == nil {
		token = strings.TrimSpace(c.Value)
	}
	if token != "" {
		_, _ = app.db.Exec(`UPDATE sessions SET active_household_id = ? WHERE token_hash = ?`, req.HouseholdID, hashToken(token))
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok"})
}

func (app *App) handleDecideMember(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if ctx.Role != "owner" {
		writeErr(w, http.StatusForbidden, "Apenas o responsável (owner) da Casa pode aprovar ou revogar membros.")
		return
	}
	var req struct {
		UserID   string `json:"user_id"`
		Decision string `json:"decision"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	targetUID := strings.TrimSpace(req.UserID)
	decision := strings.ToLower(strings.TrimSpace(req.Decision))
	if targetUID == "" || (decision != "approve" && decision != "revoke") {
		writeErr(w, http.StatusBadRequest, "Parâmetros inválidos (use decision='approve' ou 'revoke').")
		return
	}
	if targetUID == ctx.UserID && decision == "revoke" {
		writeErr(w, http.StatusBadRequest, "Não é possível revogar o próprio acesso de responsável.")
		return
	}

	newStatus := "approved"
	approvedAt := nowBRT().Format(time.RFC3339)
	if decision == "revoke" {
		newStatus = "revoked"
		approvedAt = ""
	}
	res, err := app.db.Exec(
		`UPDATE household_members SET status = ?, approved_at = ? WHERE household_id = ? AND user_id = ?`,
		newStatus, approvedAt, ctx.HouseholdID, targetUID,
	)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao atualizar membro")
		return
	}
	aff, _ := res.RowsAffected()
	if aff == 0 {
		writeErr(w, http.StatusNotFound, "Membro não encontrado nesta Casa.")
		return
	}
	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "MEMBER_"+strings.ToUpper(decision), fmt.Sprintf("Membro %s -> %s", targetUID, newStatus))
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "member_status": newStatus})
}

func (app *App) handleRotateInvite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if ctx.Role != "owner" {
		writeErr(w, http.StatusForbidden, "Apenas o responsável pode gerar novo código.")
		return
	}
	code := newInviteCode()
	if _, err := app.db.Exec(`UPDATE households SET invite_code = ? WHERE id = ?`, code, ctx.HouseholdID); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao gerar código")
		return
	}
	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "INVITE_ROTATED", "Código de convite atualizado")
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "invite_code": code})
}

func (app *App) handleLGPDExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx := app.resolveAuth(r)
	if !ctx.Authenticated {
		writeErr(w, http.StatusUnauthorized, "Autenticação necessária")
		return
	}

	var userRow map[string]interface{}
	var uid, uname, dname, tv, ta, ca string
	if err := app.db.QueryRow(
		`SELECT id, username, display_name, terms_version, terms_accepted_at, created_at FROM users WHERE id = ?`,
		ctx.UserID,
	).Scan(&uid, &uname, &dname, &tv, &ta, &ca); err == nil {
		userRow = map[string]interface{}{
			"id":                uid,
			"username":          uname,
			"display_name":      dname,
			"terms_version":     tv,
			"terms_accepted_at": ta,
			"created_at":        ca,
		}
	}

	exportData := map[string]interface{}{
		"exported_at":    nowBRT().Format(time.RFC3339),
		"legal_basis":    "LGPD Art. 18, II e V (Acesso e Portabilidade)",
		"user":           userRow,
		"household_id":   ctx.HouseholdID,
		"household_name": ctx.HouseholdName,
	}

	if ctx.Status == "approved" && ctx.HouseholdID != "" {
		analytics, _ := computeMarketIntelligence(app.db, ctx.HouseholdID, nowBRT())
		stats, _, _ := computeCatalogStats(app.db, ctx.HouseholdID, nowBRT())
		activeList, _ := loadActiveList(app.db, ctx.HouseholdID)
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "LGPD_EXPORT", "Exportação completa de dados pessoais e histórico")
		exportData["active_list"] = activeList
		exportData["catalog_stats"] = stats
		exportData["analytics"] = analytics
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="smartcart_lgpd_export.json"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(exportData)
}

func (app *App) handleLGPDDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx := app.resolveAuth(r)
	if !ctx.Authenticated {
		writeErr(w, http.StatusUnauthorized, "Autenticação necessária")
		return
	}
	if ctx.ViaIngress || ctx.UserID == "user_ha_owner" {
		writeErr(w, http.StatusBadRequest, "A conta local padrão do Home Assistant não pode ser excluída via API.")
		return
	}

	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil || strings.ToUpper(strings.TrimSpace(req.Confirm)) != "EXCLUIR" {
		writeErr(w, http.StatusBadRequest, "Para confirmar a exclusão definitiva (LGPD Art. 18, VI), envie confirm='EXCLUIR'.")
		return
	}

	// Find standalone households created by this user where no other approved members remain
	rows, err := app.db.Query(
		`SELECT h.id
		 FROM households h
		 JOIN household_members hm ON hm.household_id = h.id
		 WHERE hm.user_id = ? AND h.id != ?
		 AND (SELECT COUNT(*) FROM household_members hm2 WHERE hm2.household_id = h.id AND hm2.user_id != ?) = 0`,
		ctx.UserID, DefaultHouseholdID, ctx.UserID,
	)
	var soloHouseholds []string
	if err == nil {
		for rows.Next() {
			var hid string
			if err := rows.Scan(&hid); err == nil {
				soloHouseholds = append(soloHouseholds, hid)
			}
		}
		_ = rows.Close()
	}

	if ctx.HouseholdID != "" {
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "LGPD_DELETE", "Conta excluída definitivamente pelo titular")
	}

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao excluir conta")
		return
	}
	defer func() { _ = tx.Rollback() }()

	for _, hid := range soloHouseholds {
		_, _ = tx.Exec(`DELETE FROM audit_logs WHERE household_id = ?`, hid)
		_, _ = tx.Exec(`DELETE FROM households WHERE id = ?`, hid)
	}
	if _, err := tx.Exec(`DELETE FROM users WHERE id = ?`, ctx.UserID); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao remover usuário")
		return
	}
	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao confirmar exclusão")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "deleted",
		"message": "Todos os seus dados pessoais e sessões foram eliminados (LGPD Art. 18, VI).",
	})
}

func maskAPIKey(k string) string {
	k = strings.TrimSpace(k)
	if k == "" {
		return ""
	}
	if len(k) <= 8 {
		return "••••••••"
	}
	return k[:4] + "••••" + k[len(k)-4:]
}

func (app *App) resolveHouseholdGeminiKey(householdID string) (apiKey, source, masked string) {
	householdID = strings.TrimSpace(householdID)
	if householdID != "" {
		var hKey string
		if err := app.db.QueryRow(`SELECT gemini_api_key FROM households WHERE id = ?`, householdID).Scan(&hKey); err == nil {
			hKey = strings.TrimSpace(hKey)
			if hKey != "" {
				return hKey, "household", maskAPIKey(hKey)
			}
		}
	}
	if householdID == DefaultHouseholdID {
		addonKey := strings.TrimSpace(app.geminiAPIKey)
		if addonKey != "" {
			return addonKey, "addon", maskAPIKey(addonKey)
		}
	}
	return "", "none", ""
}

func (app *App) handleHouseholdGeminiKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if ctx.Role != "owner" {
		writeErr(w, http.StatusForbidden, "Apenas o responsável da Casa pode configurar a chave Gemini.")
		return
	}
	var req struct {
		GeminiAPIKey string `json:"gemini_api_key"`
	}
	if err := decodeJSONBodyWithLimit(w, r, &req, 4096); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	key := strings.TrimSpace(req.GeminiAPIKey)
	if len(key) > 256 {
		writeErr(w, http.StatusBadRequest, "Chave Gemini inválida (muito longa).")
		return
	}
	if key == "" {
		if _, err := app.db.Exec(`UPDATE households SET gemini_api_key = '' WHERE id = ?`, ctx.HouseholdID); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao remover chave Gemini da Casa")
			return
		}
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "GEMINI_KEY_CLEARED", "Chave própria da Casa removida")
	} else {
		if len(key) < 16 || strings.ContainsAny(key, " \t\r\n") {
			writeErr(w, http.StatusBadRequest, "Chave Gemini inválida. Cole a chave completa gerada no Google AI Studio (sem espaços).")
			return
		}
		if _, err := app.db.Exec(`UPDATE households SET gemini_api_key = ? WHERE id = ?`, key, ctx.HouseholdID); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao salvar chave Gemini da Casa")
			return
		}
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "GEMINI_KEY_UPDATED", "Chave Gemini da Casa atualizada")
	}
	gKey, gSource, gMasked := app.resolveHouseholdGeminiKey(ctx.HouseholdID)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":            "ok",
		"gemini_enabled":    gKey != "",
		"gemini_source":     gSource,
		"gemini_key_masked": gMasked,
	})
}

func detectPlatform(hint, ua string) string {
	h := strings.TrimSpace(hint)
	if h != "" && len(h) <= 48 {
		return h
	}
	l := strings.ToLower(ua)
	switch {
	case strings.Contains(l, "iphone") || strings.Contains(l, "ipad") || strings.Contains(l, "ipod"):
		return "iOS"
	case strings.Contains(l, "android"):
		return "Android"
	case strings.Contains(l, "windows"):
		return "Windows"
	case strings.Contains(l, "macintosh") || strings.Contains(l, "mac os"):
		return "macOS"
	case strings.Contains(l, "linux"):
		return "Linux"
	default:
		return "Web"
	}
}

func (app *App) handleFeedback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	if app.feedbackLimiter != nil && !app.feedbackLimiter.allow(clientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "Muitos envios seguidos. Aguarde um minuto e tente novamente.")
		return
	}
	var req struct {
		Kind               string          `json:"kind"`
		Message            string          `json:"message"`
		Contact            string          `json:"contact"`
		Platform           string          `json:"platform"`
		Images             []string        `json:"images"`
		IncludeDiagnostics bool            `json:"include_diagnostics"`
		Diagnostics        json.RawMessage `json:"diagnostics"`
	}
	if err := decodeJSONBodyWithLimit(w, r, &req, 5<<20); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	msg := strings.TrimSpace(req.Message)
	if len(msg) < 3 || len(msg) > 2000 {
		writeErr(w, http.StatusBadRequest, "Escreva uma mensagem entre 3 e 2000 caracteres.")
		return
	}
	kindRaw := strings.ToLower(strings.TrimSpace(req.Kind))
	kind := "bug"
	if kindRaw == "idea" || kindRaw == "melhoria" || kindRaw == "feature" {
		kind = "idea"
	}
	contact := strings.TrimSpace(req.Contact)
	if len(contact) > 120 {
		contact = contact[:120]
	}
	platform := detectPlatform(req.Platform, r.UserAgent())
	ctx := app.resolveAuth(r)
	userDisp := ""
	houseID := ""
	if ctx.Authenticated {
		userDisp = ctx.DisplayName
		houseID = ctx.HouseholdID
	}
	if len(req.Images) > 3 {
		writeErr(w, http.StatusBadRequest, "Anexe no máximo 3 imagens.")
		return
	}
	imagesList := make([]string, 0, len(req.Images))
	for _, im := range req.Images {
		im = strings.TrimSpace(im)
		if im == "" {
			continue
		}
		low := strings.ToLower(im[:minInt(len(im), 24)])
		okType := strings.HasPrefix(low, "data:image/png") || strings.HasPrefix(low, "data:image/jpeg") || strings.HasPrefix(low, "data:image/jpg") || strings.HasPrefix(low, "data:image/webp") || strings.HasPrefix(low, "data:image/gif")
		if !okType || len(im) > 1_600_000 {
			writeErr(w, http.StatusBadRequest, "Imagem inválida ou grande demais (máx. ~1,2 MB cada; PNG/JPEG/WebP/GIF).")
			return
		}
		imagesList = append(imagesList, im)
	}
	imagesJSON := "[]"
	if len(imagesList) > 0 {
		if b, err := json.Marshal(imagesList); err == nil {
			imagesJSON = string(b)
		}
	}

	fbID := newID("fb")
	now := nowBRT().Format(time.RFC3339)

	diagnosticsJSON := ""
	errSummary := ""
	if kind == "bug" || req.IncludeDiagnostics || len(req.Diagnostics) > 0 {
		var clientObj interface{}
		if len(req.Diagnostics) > 0 && len(req.Diagnostics) <= 64<<10 {
			cleaned := redactSecretsText(string(req.Diagnostics))
			if json.Unmarshal([]byte(cleaned), &clientObj) != nil {
				clientObj = cleaned
			}
		}
		audit := make([]map[string]string, 0)
		if ctx.Authenticated && ctx.HouseholdID != "" {
			if aRows, err := app.db.Query(
				`SELECT created_at, user_name, action, details FROM audit_logs WHERE household_id = ? ORDER BY id DESC LIMIT 15`,
				ctx.HouseholdID,
			); err == nil {
				for aRows.Next() {
					var ca, un, ac, de string
					if aRows.Scan(&ca, &un, &ac, &de) == nil {
						audit = append(audit, map[string]string{"created_at": ca, "user_name": un, "action": ac, "details": redactSecretsText(de)})
					}
				}
				_ = aRows.Close()
			}
		}
		env := map[string]interface{}{
			"client": clientObj,
			"server": map[string]interface{}{
				"received_at":   now,
				"app_version":   AppVersion,
				"authenticated": ctx.Authenticated,
				"via_ingress":   ctx.ViaIngress,
				"household_id":  ctx.HouseholdID,
				"role":          ctx.Role,
				"tunnel_active": app.getPublicURL() != "",
			},
			"recent_audit_logs": audit,
		}
		if b, err := json.Marshal(env); err == nil {
			diagnosticsJSON = string(b)
		}
		errSummary = summarizeClientErrors(clientObj)
	}

	if _, err := app.db.Exec(
		`INSERT INTO feedback_reports (id, household_id, user_display, kind, message, contact, app_version, platform, images_json, diagnostics_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		fbID, houseID, userDisp, kind, msg, contact, AppVersion, platform, imagesJSON, diagnosticsJSON, now,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao registrar feedback")
		return
	}
	go app.notifyAdminFeedback(fbID, kind, userDisp, contact, platform, msg, len(imagesList), errSummary)
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"status":  "ok",
		"id":      fbID,
		"message": "Obrigado! Seu relato foi registrado com sucesso.",
	})
}

func (app *App) handleAdminMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if ctx.HouseholdID != DefaultHouseholdID || ctx.Role != "owner" {
		writeErr(w, http.StatusForbidden, "Métricas agregadas disponíveis apenas para o administrador da instância.")
		return
	}

	nowStr := nowBRT().Format(time.RFC3339)
	cutoff7d := nowBRT().AddDate(0, 0, -7).Format(time.RFC3339)

	var totalHouseholds, externalHouseholds, activeHouseholds7d int
	var totalUsers, activeSessions, totalTrips, totalNFCe, householdsWithGemini, feedbackCount int

	_ = app.db.QueryRow(`SELECT COUNT(*) FROM households`).Scan(&totalHouseholds)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM households WHERE id <> ?`, DefaultHouseholdID).Scan(&externalHouseholds)
	_ = app.db.QueryRow(
		`SELECT COUNT(DISTINCT household_id) FROM (
			SELECT active_household_id AS household_id FROM sessions WHERE active_household_id <> '' AND created_at >= ?
			UNION
			SELECT household_id FROM shopping_list_items WHERE created_at >= ?
			UNION
			SELECT household_id FROM purchase_trips WHERE purchased_at >= ?
		)`,
		cutoff7d, cutoff7d, cutoff7d,
	).Scan(&activeHouseholds7d)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM users WHERE id <> 'user_ha_owner'`).Scan(&totalUsers)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE expires_at > ?`, nowStr).Scan(&activeSessions)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM purchase_trips`).Scan(&totalTrips)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM nfce_imports`).Scan(&totalNFCe)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM households WHERE gemini_api_key <> ''`).Scan(&householdsWithGemini)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM feedback_reports`).Scan(&feedbackCount)

	type feedbackItem struct {
		ID          string `json:"id"`
		Kind        string `json:"kind"`
		Message     string `json:"message"`
		Contact     string `json:"contact"`
		UserDisplay string `json:"user_display"`
		AppVersion  string `json:"app_version"`
		Platform    string `json:"platform"`
		CreatedAt   string `json:"created_at"`
		ImagesCount int    `json:"images_count"`
		HasDiag     bool   `json:"has_diagnostics"`
	}
	recent := make([]feedbackItem, 0)
	rows, err := app.db.Query(
		`SELECT id, kind, message, contact, user_display, app_version, platform, created_at,
		        CASE WHEN images_json IS NULL OR images_json = '' THEN 0 ELSE json_array_length(images_json) END,
		        CASE WHEN diagnostics_json <> '' THEN 1 ELSE 0 END
		 FROM feedback_reports
		 ORDER BY created_at DESC
		 LIMIT 15`,
	)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var it feedbackItem
			var hasDiag int
			if err := rows.Scan(&it.ID, &it.Kind, &it.Message, &it.Contact, &it.UserDisplay, &it.AppVersion, &it.Platform, &it.CreatedAt, &it.ImagesCount, &hasDiag); err == nil {
				it.HasDiag = hasDiag == 1
				recent = append(recent, it)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"app_version":                AppVersion,
		"total_households":           totalHouseholds,
		"external_households":        externalHouseholds,
		"active_households_7d":       activeHouseholds7d,
		"total_users":                totalUsers,
		"active_sessions":            activeSessions,
		"total_trips":                totalTrips,
		"total_nfce_imports":         totalNFCe,
		"households_with_own_gemini": householdsWithGemini,
		"feedback_count":             feedbackCount,
		"recent_feedback":            recent,
	})
}

var (
	reSecretAIza   = regexp.MustCompile(`AIza[0-9A-Za-z_-]{16,}`)
	reSecretBearer = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/=-]+`)
)

func redactSecretsText(s string) string {
	s = reSecretAIza.ReplaceAllString(s, "[REDACTED]")
	return reSecretBearer.ReplaceAllString(s, "Bearer [REDACTED]")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// summarizeClientErrors extrai erros JS e chamadas HTTP com falha dos eventos do cliente.
func summarizeClientErrors(client interface{}) string {
	m, ok := client.(map[string]interface{})
	if !ok {
		return ""
	}
	events, _ := m["events"].([]interface{})
	var lines []string
	for _, e := range events {
		ev, ok := e.(map[string]interface{})
		if !ok {
			continue
		}
		t, _ := ev["t"].(string)
		switch t {
		case "js_error", "console_error":
			msg, _ := ev["msg"].(string)
			if msg != "" {
				lines = append(lines, "• "+t+": "+msg)
			}
		case "api":
			st, _ := ev["status"].(float64)
			if st == 0 || st >= 400 {
				meth, _ := ev["method"].(string)
				path, _ := ev["path"].(string)
				em, _ := ev["error"].(string)
				lines = append(lines, fmt.Sprintf("• API %s %s → %d %s", meth, path, int(st), em))
			}
		}
	}
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	return strings.Join(lines, "\n")
}

func (app *App) handleAdminFeedbackByID(w http.ResponseWriter, r *http.Request) {
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if ctx.HouseholdID != DefaultHouseholdID || ctx.Role != "owner" {
		writeErr(w, http.StatusForbidden, "Disponível apenas para o administrador da instância.")
		return
	}
	id := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/feedback/"))
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusNotFound, "Relato não encontrado")
		return
	}
	switch r.Method {
	case http.MethodGet:
		var fb struct {
			ID, Kind, Message, Contact, UserDisplay, AppVersion, Platform, CreatedAt string
			ImagesJSON, DiagJSON                                                     string
		}
		err := app.db.QueryRow(
			`SELECT id, kind, message, contact, user_display, app_version, platform, created_at, images_json, diagnostics_json
			 FROM feedback_reports WHERE id = ?`, id,
		).Scan(&fb.ID, &fb.Kind, &fb.Message, &fb.Contact, &fb.UserDisplay, &fb.AppVersion, &fb.Platform, &fb.CreatedAt, &fb.ImagesJSON, &fb.DiagJSON)
		if err != nil {
			writeErr(w, http.StatusNotFound, "Relato não encontrado")
			return
		}
		images := []string{}
		_ = json.Unmarshal([]byte(fb.ImagesJSON), &images)
		var diag interface{}
		if fb.DiagJSON != "" {
			_ = json.Unmarshal([]byte(fb.DiagJSON), &diag)
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"id":           fb.ID,
			"kind":         fb.Kind,
			"message":      fb.Message,
			"contact":      fb.Contact,
			"user_display": fb.UserDisplay,
			"app_version":  fb.AppVersion,
			"platform":     fb.Platform,
			"created_at":   fb.CreatedAt,
			"images":       images,
			"diagnostics":  diag,
		})
	case http.MethodDelete:
		res, err := app.db.Exec(`DELETE FROM feedback_reports WHERE id = ?`, id)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao excluir relato")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, http.StatusNotFound, "Relato não encontrado")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "deleted"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
	}
}
