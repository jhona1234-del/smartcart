package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func setupTestApp(t *testing.T) (*App, http.Handler) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "smartcart_test.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	app := newApp(db, "test-internal-api-key-32bytes-minimum!!", true)
	app.authLimiter = newRateLimiter(0)
	app.feedbackLimiter = newRateLimiter(0)
	return app, app.routes()
}

func doReq(t *testing.T, h http.Handler, method, path, token string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMultiTenantRBACAndApprovalIsolation(t *testing.T) {
	_, h := setupTestApp(t)

	// 1. User A creates household A
	rA := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "alice",
		"display_name":   "Alice",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Alice",
	})
	if rA.Code != http.StatusCreated {
		t.Fatalf("register Alice failed: %d %s", rA.Code, rA.Body.String())
	}
	var resA map[string]interface{}
	_ = json.Unmarshal(rA.Body.Bytes(), &resA)
	tokA, _ := resA["token"].(string)

	// Get invite code for Casa Alice
	rMeA := doReq(t, h, "GET", "/api/v1/me", tokA, nil)
	var meA map[string]interface{}
	_ = json.Unmarshal(rMeA.Body.Bytes(), &meA)
	inviteA, _ := meA["invite_code"].(string)
	if inviteA == "" {
		t.Fatalf("expected invite code for Alice")
	}

	// Alice adds an item
	rAdd := doReq(t, h, "POST", "/api/v1/list/items", tokA, map[string]interface{}{
		"name": "Café Especial", "planned_qty": 1, "unit": "g", "pack_size": 500,
	})
	if rAdd.Code != http.StatusCreated {
		t.Fatalf("Alice add item: %d %s", rAdd.Code, rAdd.Body.String())
	}

	// 2. User B registers with Alice's invite code -> MUST be pending and blocked (403)
	rB := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":     "bob",
		"display_name": "Bob",
		"password":     "SenhaForte123",
		"accept_terms": true,
		"invite_code":  inviteA,
	})
	if rB.Code != http.StatusCreated {
		t.Fatalf("register Bob: %d %s", rB.Code, rB.Body.String())
	}
	var resB map[string]interface{}
	_ = json.Unmarshal(rB.Body.Bytes(), &resB)
	tokB, _ := resB["token"].(string)
	if resB["status"] != "pending" {
		t.Fatalf("Bob should be pending, got %v", resB["status"])
	}

	rDashBForbidden := doReq(t, h, "GET", "/api/v1/dashboard", tokB, nil)
	if rDashBForbidden.Code != http.StatusForbidden {
		t.Fatalf("Pending user Bob accessed dashboard! code=%d", rDashBForbidden.Code)
	}

	// 3. Alice approves Bob -> Bob can now see Casa Alice's item
	rMeA2 := doReq(t, h, "GET", "/api/v1/me", tokA, nil)
	var meA2 struct {
		PendingRequests []struct {
			UserID string `json:"user_id"`
		} `json:"pending_requests"`
	}
	_ = json.Unmarshal(rMeA2.Body.Bytes(), &meA2)
	if len(meA2.PendingRequests) != 1 {
		t.Fatalf("expected 1 pending request, got %d", len(meA2.PendingRequests))
	}
	rDec := doReq(t, h, "POST", "/api/v1/households/members/decide", tokA, map[string]interface{}{
		"user_id":  meA2.PendingRequests[0].UserID,
		"decision": "approve",
	})
	if rDec.Code != http.StatusOK {
		t.Fatalf("approve Bob failed: %d %s", rDec.Code, rDec.Body.String())
	}
	rDashBOK := doReq(t, h, "GET", "/api/v1/dashboard", tokB, nil)
	if rDashBOK.Code != http.StatusOK {
		t.Fatalf("Approved Bob should access dashboard: %d %s", rDashBOK.Code, rDashBOK.Body.String())
	}

	// 4. User C in separate Casa must see 0 items from Casa Alice
	rC := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "carol",
		"display_name":   "Carol",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Carol",
	})
	var resC map[string]interface{}
	_ = json.Unmarshal(rC.Body.Bytes(), &resC)
	tokC, _ := resC["token"].(string)

	rDashC := doReq(t, h, "GET", "/api/v1/dashboard", tokC, nil)
	var dashC struct {
		ActiveList []ShoppingListItemView `json:"active_list"`
	}
	_ = json.Unmarshal(rDashC.Body.Bytes(), &dashC)
	if len(dashC.ActiveList) != 0 {
		t.Fatalf("Tenant leak: Carol saw %d items from Alice!", len(dashC.ActiveList))
	}
}

func TestShrinkflationAndForecastAnalytics(t *testing.T) {
	app, h := setupTestApp(t)

	// Register user
	rU := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "jhon",
		"display_name":   "Jhon",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Teste",
	})
	var regRes struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rU.Body.Bytes(), &regRes)
	tok := regRes.Token
	hid := regRes.HouseholdID

	// Seed 3 historical purchases 15 days apart (days -46, -31, -16 -> median cycle 15d, overdue by 1d)
	now := nowBRT()
	itemID, _, _, err := upsertCatalogItem(app.db, hid, "Café Pilão", "Mercearia", "g", 500)
	if err != nil {
		t.Fatalf("upsertCatalogItem: %v", err)
	}
	dates := []struct {
		daysAgo int
		store   string
		pack    float64
		price   float64
	}{
		{46, "Zaffari", 500, 18.00},  // R$ 36.00/kg
		{31, "Atacadão", 500, 16.50}, // R$ 33.00/kg (best)
		{16, "Zaffari", 500, 18.00},  // R$ 36.00/kg (last)
	}
	for _, d := range dates {
		dt := now.AddDate(0, 0, -d.daysAgo)
		tripID := newID("trp")
		wd := int(dt.Weekday())
		norm, base := computeNormalizedPrice(d.price, d.pack, "g")
		_, _ = app.db.Exec(
			`INSERT INTO purchase_trips (id, household_id, store_id, store_name, purchased_at, weekday, total_spent, items_count, buyer_name)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 1, 'Jhon')`,
			tripID, hid, "st_"+d.store, d.store, dt.Format(time.RFC3339), wd, d.price,
		)
		_, _ = app.db.Exec(
			`INSERT INTO purchase_history (id, household_id, trip_id, item_id, store_id, store_name, purchased_at, weekday, month, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, buyer_name)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 'g', ?, ?, ?, ?, ?, 'Jhon')`,
			newID("ph"), hid, tripID, itemID, "st_"+d.store, d.store, dt.Format(time.RFC3339), wd, int(dt.Month()), d.pack, d.price, d.price, norm, base,
		)
	}

	// Verify analytics cycle=15d, overdue, best store = Atacadão
	rAn := doReq(t, h, "GET", "/api/v1/analytics", tok, nil)
	if rAn.Code != http.StatusOK {
		t.Fatalf("analytics: %d %s", rAn.Code, rAn.Body.String())
	}
	var an AnalyticsResponse
	_ = json.Unmarshal(rAn.Body.Bytes(), &an)
	if len(an.CatalogForecast) != 1 {
		t.Fatalf("expected 1 catalog item, got %d", len(an.CatalogForecast))
	}
	cf := an.CatalogForecast[0]
	if cf.AvgDurationDays != 15 {
		t.Fatalf("AvgDurationDays = %d, want 15", cf.AvgDurationDays)
	}
	if cf.ReplenishStatus != "overdue" {
		t.Fatalf("ReplenishStatus = %q, want overdue (daysSinceLast=%d)", cf.ReplenishStatus, cf.DaysSinceLast)
	}
	if an.BestStore != "Atacadão" {
		t.Fatalf("BestStore = %q, want Atacadão", an.BestStore)
	}

	// Shrinkflation check: add Café Pilão 400g at R$ 16.00 (sticker looks 11.1% cheaper than 18.00, but 40.00/kg vs 36.00/kg is +11.1% more expensive!)
	rAdd := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{
		"name": "Café Pilão", "planned_qty": 1, "unit": "g", "pack_size": 400,
	})
	var addRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd.Body.Bytes(), &addRes)

	rChk := doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, tok, map[string]interface{}{
		"checked":         true,
		"paid_unit_price": 16.00,
		"pack_size":       400,
	})
	var chkRes struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rChk.Body.Bytes(), &chkRes)
	if chkRes.Item.PriceDiffPct >= 0 {
		t.Fatalf("raw price diff should be negative, got %v", chkRes.Item.PriceDiffPct)
	}
	if chkRes.Item.NormDiffPct <= 10.5 || chkRes.Item.NormDiffPct >= 11.5 {
		t.Fatalf("expected NormDiffPct ~ +11.1%% for shrinkflation (400g @ 16 vs 500g @ 18), got %v", chkRes.Item.NormDiffPct)
	}
}

func TestLGPDExportAndDeleteAccount(t *testing.T) {
	app, h := setupTestApp(t)

	rU := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "lgpd_user",
		"display_name":   "Titular LGPD",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa LGPD",
	})
	var regRes struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rU.Body.Bytes(), &regRes)
	tok := regRes.Token

	rExp := doReq(t, h, "GET", "/api/v1/lgpd/export", tok, nil)
	if rExp.Code != http.StatusOK || !bytes.Contains(rExp.Body.Bytes(), []byte("Titular LGPD")) {
		t.Fatalf("LGPD export failed: %d %s", rExp.Code, rExp.Body.String())
	}

	// Wrong confirmation must fail
	rDelBad := doReq(t, h, "DELETE", "/api/v1/lgpd/account", tok, map[string]interface{}{"confirm": "nao"})
	if rDelBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad confirm, got %d", rDelBad.Code)
	}

	// Exact confirmation deletes user and solo household
	rDelOK := doReq(t, h, "DELETE", "/api/v1/lgpd/account", tok, map[string]interface{}{"confirm": "EXCLUIR"})
	if rDelOK.Code != http.StatusOK {
		t.Fatalf("LGPD delete failed: %d %s", rDelOK.Code, rDelOK.Body.String())
	}

	var cnt int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM households WHERE id = ?`, regRes.HouseholdID).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("expected solo household %s to cascade delete, still exists", regRes.HouseholdID)
	}

	rAfter := doReq(t, h, "GET", "/api/v1/dashboard", tok, nil)
	if rAfter.Code != http.StatusUnauthorized {
		t.Fatalf("deleted user session still valid: %d", rAfter.Code)
	}
}

func TestStoreRenameAndDelete(t *testing.T) {
	app, h := setupTestApp(t)

	// User A creates household + store + finishes a trip
	rA := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "store_a",
		"display_name":   "Store A",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Store A",
	})
	var resA struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rA.Body.Bytes(), &resA)
	tokA := resA.Token

	// Create 2 stores
	rS1 := doReq(t, h, "POST", "/api/v1/stores", tokA, map[string]interface{}{"name": "Mercado Antigo"})
	var s1 Store
	_ = json.Unmarshal(rS1.Body.Bytes(), &s1)
	rS2 := doReq(t, h, "POST", "/api/v1/stores", tokA, map[string]interface{}{"name": "Outro Mercado"})
	if rS2.Code != http.StatusCreated {
		t.Fatalf("create store 2: %d", rS2.Code)
	}

	// Add item, check with s1, finish trip
	rAdd := doReq(t, h, "POST", "/api/v1/list/items", tokA, map[string]interface{}{"name": "Arroz", "planned_qty": 1, "unit": "kg", "pack_size": 5})
	var addRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd.Body.Bytes(), &addRes)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, tokA, map[string]interface{}{"checked": true, "paid_unit_price": 25.0, "store_id": s1.ID})
	rFin := doReq(t, h, "POST", "/api/v1/trips/finish", tokA, map[string]interface{}{"store_id": s1.ID})
	if rFin.Code != http.StatusOK {
		t.Fatalf("finish trip: %d %s", rFin.Code, rFin.Body.String())
	}

	// Duplicate rename -> 409
	rDup := doReq(t, h, "PATCH", "/api/v1/stores/"+s1.ID, tokA, map[string]interface{}{"name": "outro mercado"})
	if rDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate rename, got %d %s", rDup.Code, rDup.Body.String())
	}

	// Cross-tenant isolation: User B cannot rename/delete User A's store -> 404
	rB := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "store_b",
		"display_name":   "Store B",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Store B",
	})
	var resB struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rB.Body.Bytes(), &resB)
	if rCross := doReq(t, h, "PATCH", "/api/v1/stores/"+s1.ID, resB.Token, map[string]interface{}{"name": "Hack"}); rCross.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant PATCH should be 404, got %d", rCross.Code)
	}
	if rCrossDel := doReq(t, h, "DELETE", "/api/v1/stores/"+s1.ID, resB.Token, nil); rCrossDel.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant DELETE should be 404, got %d", rCrossDel.Code)
	}

	// Valid rename updates stores + purchase_trips + purchase_history
	rRen := doReq(t, h, "PATCH", "/api/v1/stores/"+s1.ID, tokA, map[string]interface{}{"name": "Mercado Novo"})
	if rRen.Code != http.StatusOK {
		t.Fatalf("rename failed: %d %s", rRen.Code, rRen.Body.String())
	}
	var tripStoreName, histStoreName string
	_ = app.db.QueryRow(`SELECT store_name FROM purchase_trips WHERE household_id = ? LIMIT 1`, resA.HouseholdID).Scan(&tripStoreName)
	_ = app.db.QueryRow(`SELECT store_name FROM purchase_history WHERE household_id = ? LIMIT 1`, resA.HouseholdID).Scan(&histStoreName)
	if tripStoreName != "Mercado Novo" || histStoreName != "Mercado Novo" {
		t.Fatalf("expected renamed store in history, got trip=%q hist=%q", tripStoreName, histStoreName)
	}

	// Add unchecked item referencing s1, delete s1 -> active item store_id cleared, trip preserved
	rAdd2 := doReq(t, h, "POST", "/api/v1/list/items", tokA, map[string]interface{}{"name": "Feijão", "planned_qty": 1, "unit": "kg", "pack_size": 1})
	var add2 struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd2.Body.Bytes(), &add2)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+add2.ID, tokA, map[string]interface{}{"store_id": s1.ID})

	rDel := doReq(t, h, "DELETE", "/api/v1/stores/"+s1.ID, tokA, nil)
	if rDel.Code != http.StatusOK {
		t.Fatalf("delete store failed: %d %s", rDel.Code, rDel.Body.String())
	}
	var clearedStoreID string
	_ = app.db.QueryRow(`SELECT store_id FROM shopping_list_items WHERE id = ?`, add2.ID).Scan(&clearedStoreID)
	if clearedStoreID != "" {
		t.Fatalf("expected shopping_list_items.store_id cleared, got %q", clearedStoreID)
	}
	var tripCnt int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM purchase_trips WHERE household_id = ?`, resA.HouseholdID).Scan(&tripCnt)
	if tripCnt != 1 {
		t.Fatalf("expected historical trip preserved, got %d", tripCnt)
	}
}

func TestAuditOnlyViaHA(t *testing.T) {
	_, h := setupTestApp(t)

	// Standalone user must NOT see audit logs in /me and must get 403 on /api/v1/audit
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "ext_user",
		"display_name":   "Externo",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Externa",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)

	rMe := doReq(t, h, "GET", "/api/v1/me", reg.Token, nil)
	var me map[string]interface{}
	_ = json.Unmarshal(rMe.Body.Bytes(), &me)
	if can, _ := me["can_view_audit"].(bool); can {
		t.Fatalf("standalone user should have can_view_audit=false")
	}
	if _, has := me["audit_logs"]; has {
		t.Fatalf("/api/v1/me should not expose audit_logs inline")
	}

	rAudExt := doReq(t, h, "GET", "/api/v1/audit", reg.Token, nil)
	if rAudExt.Code != http.StatusForbidden {
		t.Fatalf("standalone /api/v1/audit should be 403, got %d", rAudExt.Code)
	}

	// Simulated HA Ingress request MUST have can_view_audit=true and 200 on /api/v1/audit
	reqMeHA := httptest.NewRequest("GET", "/api/v1/me", nil)
	reqMeHA.RemoteAddr = "127.0.0.1:12345"
	reqMeHA.Header.Set("X-Ingress-Path", "/api/hassio_ingress/test")
	recMeHA := httptest.NewRecorder()
	h.ServeHTTP(recMeHA, reqMeHA)
	var meHA map[string]interface{}
	_ = json.Unmarshal(recMeHA.Body.Bytes(), &meHA)
	if can, _ := meHA["can_view_audit"].(bool); !can {
		t.Fatalf("HA Ingress user should have can_view_audit=true, body=%s", recMeHA.Body.String())
	}

	reqAudHA := httptest.NewRequest("GET", "/api/v1/audit", nil)
	reqAudHA.RemoteAddr = "127.0.0.1:12345"
	reqAudHA.Header.Set("X-Ingress-Path", "/api/hassio_ingress/test")
	recAudHA := httptest.NewRecorder()
	h.ServeHTTP(recAudHA, reqAudHA)
	if recAudHA.Code != http.StatusOK {
		t.Fatalf("HA Ingress /api/v1/audit should be 200, got %d %s", recAudHA.Code, recAudHA.Body.String())
	}
}

func TestWeighedItemNormalizationAndTotal(t *testing.T) {
	_, h := setupTestApp(t)

	rU := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "weight_u",
		"display_name":   "Balanca",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Balanca",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rU.Body.Bytes(), &reg)
	tok := reg.Token

	// 1st purchase: 0.6 kg @ R$ 39.90/kg -> total R$ 23.94
	rAdd1 := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{
		"name": "Alcatra", "planned_qty": 0.6, "unit": "kg",
	})
	var a1 struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd1.Body.Bytes(), &a1)

	rChk1 := doReq(t, h, "PATCH", "/api/v1/list/items/"+a1.ID, tok, map[string]interface{}{
		"checked":         true,
		"planned_qty":     0.6,
		"unit":            "kg",
		"pack_size":       1,
		"paid_unit_price": 39.90,
	})
	var c1 struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rChk1.Body.Bytes(), &c1)
	if c1.Item.PaidTotalPrice != 23.94 {
		t.Fatalf("expected PaidTotalPrice=23.94, got %v", c1.Item.PaidTotalPrice)
	}
	_ = doReq(t, h, "POST", "/api/v1/trips/finish", tok, map[string]interface{}{"store_name": "Zaffari"})

	// 2nd purchase: 0.85 kg @ R$ 38.00/kg -> total R$ 32.30, diff = -4.8%
	rAdd2 := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{
		"name": "Alcatra", "planned_qty": 0.85, "unit": "kg",
	})
	var a2 struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd2.Body.Bytes(), &a2)
	rChk2 := doReq(t, h, "PATCH", "/api/v1/list/items/"+a2.ID, tok, map[string]interface{}{
		"checked":         true,
		"planned_qty":     0.85,
		"unit":            "kg",
		"pack_size":       1,
		"paid_unit_price": 38.00,
	})
	var c2 struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rChk2.Body.Bytes(), &c2)
	if c2.Item.PaidTotalPrice != 32.30 {
		t.Fatalf("expected PaidTotalPrice=32.30, got %v", c2.Item.PaidTotalPrice)
	}
	if c2.Item.NormDiffPct != -4.8 || c2.Item.PriceDiffPct != -4.8 {
		t.Fatalf("expected -4.8%% diff, got norm=%v raw=%v", c2.Item.NormDiffPct, c2.Item.PriceDiffPct)
	}
}

func TestEditCheckedItemAndNotePersistence(t *testing.T) {
	_, h := setupTestApp(t)
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "tester_edit",
		"display_name":   "Tester",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Edit",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)
	tok := reg.Token

	// Add item with note
	rAdd := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{
		"name":        "Amaciante",
		"planned_qty": 2,
		"unit":        "un",
		"note":        "Regular 2L",
	})
	var addRes struct {
		ID   string               `json:"id"`
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rAdd.Body.Bytes(), &addRes)
	if addRes.Item.Note != "Regular 2L" {
		t.Fatalf("expected note 'Regular 2L', got %q", addRes.Item.Note)
	}

	// Check with qty=2 @ R$ 15.00
	rChk := doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, tok, map[string]interface{}{
		"checked":         true,
		"planned_qty":     2,
		"paid_unit_price": 15.00,
	})
	var chkRes struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rChk.Body.Bytes(), &chkRes)
	if !chkRes.Item.Checked || chkRes.Item.PaidTotalPrice != 30.00 {
		t.Fatalf("expected checked total 30.00, got checked=%v total=%v", chkRes.Item.Checked, chkRes.Item.PaidTotalPrice)
	}
	origCheckedAt := chkRes.Item.CheckedAt

	// Edit ALREADY-CHECKED item -> qty=1, price=18.50, note="Concentrado 500ml"
	rEdit := doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, tok, map[string]interface{}{
		"planned_qty":     1,
		"paid_unit_price": 18.50,
		"note":            "Concentrado 500ml",
	})
	var editRes struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rEdit.Body.Bytes(), &editRes)
	if !editRes.Item.Checked {
		t.Fatalf("item must remain checked after edit")
	}
	if editRes.Item.PlannedQty != 1 || editRes.Item.PaidTotalPrice != 18.50 || editRes.Item.Note != "Concentrado 500ml" {
		t.Fatalf("unexpected edited item: %+v", editRes.Item)
	}
	if editRes.Item.CheckedAt != origCheckedAt {
		t.Fatalf("expected checked_at preserved (%s vs %s)", origCheckedAt, editRes.Item.CheckedAt)
	}

	// Finish trip and confirm purchase_history + catalog last_note persisted
	rFin := doReq(t, h, "POST", "/api/v1/trips/finish", tok, map[string]interface{}{"store_name": "Zaffari"})
	if rFin.Code != http.StatusOK {
		t.Fatalf("finish trip failed: %d %s", rFin.Code, rFin.Body.String())
	}

	rHist := doReq(t, h, "GET", "/api/v1/items/"+addRes.Item.ItemID+"/history", tok, nil)
	var hist struct {
		Item    CatalogItemView      `json:"item"`
		History []PurchaseHistoryRow `json:"history"`
	}
	_ = json.Unmarshal(rHist.Body.Bytes(), &hist)
	if len(hist.History) != 1 || hist.History[0].Note != "Concentrado 500ml" {
		t.Fatalf("expected history note 'Concentrado 500ml', got %+v", hist.History)
	}
	if hist.Item.LastNote != "Concentrado 500ml" {
		t.Fatalf("expected catalog last_note 'Concentrado 500ml', got %q", hist.Item.LastNote)
	}
}

func TestNFCeHTMLParsersAndCaptcha(t *testing.T) {
	app, h := setupTestApp(t)

	// SSRF protection must block loopback and LAN when allowTestNFCeHosts == false
	if _, err := validateNFCeURL("http://127.0.0.1:8123/api", false); err == nil {
		t.Fatalf("expected loopback blocked")
	}
	if _, err := validateNFCeURL("http://192.168.100.10:8123/", false); err == nil {
		t.Fatalf("expected private LAN IP blocked")
	}
	if _, err := validateNFCeURL("https://www.sefaz.rs.gov.br/NFCE/NFCE-COM.aspx?p=43261293015006000113650010000123451000123456|2|1|1|ABC", false); err != nil {
		t.Fatalf("expected official SEFAZ-RS URL allowed, got %v", err)
	}

	// Layout 1: SVRS #tabResult
	svrsHTML := `<!doctype html><html><body>
		<div id="u20" class="txtTopo">COMPANHIA ZAFFARI COMERCIO E INDUSTRIA</div>
		<div>CNPJ: 93.015.006/0001-13</div>
		<div>Emissão: 20/12/2026 14:10:00</div>
		<table id="tabResult">
			<tr>
				<td><span class="txtTit">LEITE UHT INT ELEGE 1L</span> <span class="RCod">(Código: 12345)</span>
				<span class="Rqtd"><strong>Qtde.:</strong>2</span> <span class="RUN"><strong>UN:</strong>UN</span>
				<span class="RvlUnit"><strong>Vl. Unit.:</strong>5,49</span></td>
				<td><span class="valor">10,98</span></td>
			</tr>
		</table>
		<div id="totalNota"><span class="totalNumb txtMax">10,98</span></div>
	</body></html>`
	p1, err := parseNFCeHTML(svrsHTML, "https://www.sefaz.rs.gov.br/NFCE/NFCE-COM.aspx?p=43261293015006000113650010000123451000123456|2|1|1|ABC")
	if err != nil {
		t.Fatalf("svrs parse err: %v", err)
	}
	if p1.Layout != "svrs_tabresult" || p1.StoreCNPJ != "93015006000113" || p1.TotalBRL != 10.98 || len(p1.Items) != 1 {
		t.Fatalf("unexpected svrs parse: %+v", p1)
	}
	if p1.AccessKey != "43261293015006000113650010000123451000123456" {
		t.Fatalf("unexpected access key: %s", p1.AccessKey)
	}

	// Layout 2: Classic SEFAZ-RS NFCDetalhe_Item
	classicHTML := `<html><body>
		<div class="NFCCabecalho_SubTitulo">ATACADAO S.A.</div>
		<p>CNPJ: 75.315.333/0001-09</p>
		<table><tr>
			<td class="NFCDetalhe_Item">001</td>
			<td class="NFCDetalhe_Item">PAP HIG NEVE FD 12X30M</td>
			<td class="NFCDetalhe_Item">1,0000</td>
			<td class="NFCDetalhe_Item">PCT</td>
			<td class="NFCDetalhe_Item">23,50</td>
			<td class="NFCDetalhe_Item">23,50</td>
		</tr></table>
		<p>Valor a pagar R$ 23,50</p>
	</body></html>`
	p2, err := parseNFCeHTML(classicHTML, "")
	if err != nil {
		t.Fatalf("classic parse err: %v", err)
	}
	if p2.Layout != "sefaz_rs_classic" || len(p2.Items) != 1 || p2.Items[0].TotalPrice != 23.50 {
		t.Fatalf("unexpected classic parse: %+v", p2)
	}
	if !strings.Contains(p2.Items[0].ExtractedNote, "12x30m") {
		t.Fatalf("expected extracted note 12x30m, got %q", p2.Items[0].ExtractedNote)
	}

	// Layout 3: Escaped JS HTML + iframe redirect + CAPTCHA via httptest.Server
	escapedHTML := `<html><script type="text/javascript">var DanfeNFCe = "<table id=\"tabResult\"><tr><td><span class=\"txtTit\">CAFE MELITTA 500G</span><span class=\"Rqtd\">1</span><span class=\"RUN\">UN</span><span class=\"RvlUnit\">19,90</span></td><td><span class=\"valor\">19,90</span></td></tr></table>";</script></html>`
	pEsc, err := parseNFCeHTML(escapedHTML, "")
	if err != nil || len(pEsc.Items) != 1 || pEsc.Items[0].TotalPrice != 19.90 {
		t.Fatalf("escaped js parse failed: %v %+v", err, pEsc)
	}

	// Plain text paste
	plain := "SUPERMERCADO EXEMPLO\nCNPJ: 12.345.678/0001-99\nAMAC DOWNY CONC 500ML\n(Código: 789123)\nQtde.: 2 UN: UN Vl. Unit.: 14,90 Vl. Total 29,80\nValor a pagar R$: 29,80\n"
	pTxt, err := parseNFCePlainText(plain)
	if err != nil || len(pTxt.Items) != 1 || pTxt.TotalBRL != 29.80 {
		t.Fatalf("plain text parse failed: %v %+v", err, pTxt)
	}
	if !strings.Contains(pTxt.Items[0].ExtractedNote, "Concentrado") {
		t.Fatalf("expected Concentrado in note, got %q", pTxt.Items[0].ExtractedNote)
	}

	// Test iframe + CAPTCHA HTTP endpoints
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wrapper":
			_, _ = w.Write([]byte(`<html><body><iframe src="` + ts.URL + `/ConsultaPublicaDfe"></iframe></body></html>`))
		case "/ConsultaPublicaDfe":
			_, _ = w.Write([]byte(svrsHTML))
		case "/captcha":
			_, _ = w.Write([]byte(`<html><body><div class="g-recaptcha"></div>Não sou um robô</body></html>`))
		}
	}))
	defer ts.Close()

	app.allowTestNFCeHosts = true
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "tester_nfce",
		"display_name":   "Tester",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa NFCe",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)

	rIframe := doReq(t, h, "POST", "/api/v1/nfce/parse", reg.Token, map[string]interface{}{"url": ts.URL + "/wrapper"})
	if rIframe.Code != http.StatusOK {
		t.Fatalf("iframe fetch failed: %d %s", rIframe.Code, rIframe.Body.String())
	}

	rCap := doReq(t, h, "POST", "/api/v1/nfce/parse", reg.Token, map[string]interface{}{"url": ts.URL + "/captcha"})
	if rCap.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on captcha, got %d %s", rCap.Code, rCap.Body.String())
	}
	var capRes map[string]interface{}
	_ = json.Unmarshal(rCap.Body.Bytes(), &capRes)
	if capRes["captcha_required"] != true {
		t.Fatalf("expected captcha_required=true, got %+v", capRes)
	}
}

func TestNFCeSemanticMatchingReconcileAndApply(t *testing.T) {
	_, h := setupTestApp(t)
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "tester_sem",
		"display_name":   "Jhonatan",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Semantica",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)
	tok := reg.Token

	// Create store Zaffari
	_ = doReq(t, h, "POST", "/api/v1/stores", tok, map[string]interface{}{"name": "Zaffari"})

	// Seed catalog + active list:
	// - Leite (checked qty=2 @ R$ 5.00 = 10.00) -> diff on receipt (qty 1 @ 5.49)
	// - Amaciante (unchecked) -> on_list_unchecked on receipt
	// - Papel Higiênico (catalog only) -> new_in_nfce matched to catalog
	// - Café (checked qty=1 @ R$ 18.00) -> missing_from_nfce
	addItem := func(name, unit string, qty float64) (string, string) {
		r := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{"name": name, "unit": unit, "planned_qty": qty})
		var res struct {
			ID   string               `json:"id"`
			Item ShoppingListItemView `json:"item"`
		}
		_ = json.Unmarshal(r.Body.Bytes(), &res)
		return res.ID, res.Item.ItemID
	}
	leiteListID, _ := addItem("Leite", "L", 2)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+leiteListID, tok, map[string]interface{}{"checked": true, "planned_qty": 2, "paid_unit_price": 5.00})
	_, _ = addItem("Amaciante", "un", 1)
	_ = doReq(t, h, "POST", "/api/v1/catalog", tok, map[string]interface{}{"name": "Papel Higiênico", "unit": "pct"})
	cafeListID, _ := addItem("Café", "un", 1)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+cafeListID, tok, map[string]interface{}{"checked": true, "planned_qty": 1, "paid_unit_price": 18.00})

	// Receipt total = 5.49 + 14.90 + 23.50 + 6.99 = 50.88
	ak := "43261293015006000113650010000999991000099999"
	receiptHTML := `<html><body>
		<div id="u20">COMPANHIA ZAFFARI COMERCIO E INDUSTRIA</div>
		<div>CNPJ: 93.015.006/0001-13</div>
		<div>Emissão: 20/12/2026 14:30:00</div>
		<table id="tabResult">
			<tr><td><span class="txtTit">LEITE UHT INT ELEGE 1L</span><span class="Rqtd">1</span><span class="RUN">UN</span><span class="RvlUnit">5,49</span></td><td><span class="valor">5,49</span></td></tr>
			<tr><td><span class="txtTit">AMAC DOWNY CONC 500ML</span><span class="Rqtd">1</span><span class="RUN">UN</span><span class="RvlUnit">14,90</span></td><td><span class="valor">14,90</span></td></tr>
			<tr><td><span class="txtTit">PAP HIG NEVE FD 12X30M</span><span class="Rqtd">1</span><span class="RUN">PCT</span><span class="RvlUnit">23,50</span></td><td><span class="valor">23,50</span></td></tr>
			<tr><td><span class="txtTit">CHOC LACTA AO LEITE 90G</span><span class="Rqtd">1</span><span class="RUN">UN</span><span class="RvlUnit">6,99</span></td><td><span class="valor">6,99</span></td></tr>
		</table>
		<div id="totalNota"><span class="totalNumb txtMax">50,88</span></div>
	</body></html>`

	rParse := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{
		"url":      "https://www.sefaz.rs.gov.br/NFCE/NFCE-COM.aspx?p=" + ak + "|2|1|1|XYZ",
		"raw_html": receiptHTML,
	})
	if rParse.Code != http.StatusOK {
		t.Fatalf("nfce parse failed: %d %s", rParse.Code, rParse.Body.String())
	}
	var pr NFCeParseResponse
	_ = json.Unmarshal(rParse.Body.Bytes(), &pr)

	if pr.Store.Name != "Zaffari" || pr.Store.MatchedBy != "name" {
		t.Fatalf("expected store Zaffari matched by name, got %+v", pr.Store)
	}
	if len(pr.MissingFromNFCe) != 1 || pr.MissingFromNFCe[0].Name != "Café" {
		t.Fatalf("expected Café missing_from_nfce, got %+v", pr.MissingFromNFCe)
	}

	byDesc := make(map[string]NFCeReconciledItem)
	for _, it := range pr.Items {
		byDesc[it.RawDesc] = it
	}
	if byDesc["LEITE UHT INT ELEGE 1L"].MatchStatus != "diff" || byDesc["LEITE UHT INT ELEGE 1L"].MatchedItemName != "Leite" {
		t.Fatalf("expected Leite=diff, got %+v", byDesc["LEITE UHT INT ELEGE 1L"])
	}
	amac := byDesc["AMAC DOWNY CONC 500ML"]
	if amac.MatchStatus != "on_list_unchecked" || amac.MatchedItemName != "Amaciante" || !strings.Contains(amac.ExtractedNote, "Concentrado") || !strings.Contains(amac.ExtractedNote, "500ml") {
		t.Fatalf("unexpected Amaciante match: %+v", amac)
	}
	pap := byDesc["PAP HIG NEVE FD 12X30M"]
	if pap.MatchStatus != "new_in_nfce" || pap.MatchedItemName != "Papel Higiênico" || !strings.Contains(pap.ExtractedNote, "12x30m") {
		t.Fatalf("unexpected Papel Higiênico match: %+v", pap)
	}

	// Apply with mode=sync_cart, unchecking Café
	var applyItems []map[string]interface{}
	for _, it := range pr.Items {
		applyItems = append(applyItems, map[string]interface{}{
			"action":      "apply",
			"raw_desc":    it.RawDesc,
			"raw_code":    it.RawCode,
			"item_id":     it.MatchedItemID,
			"new_name":    it.SuggestedNewName,
			"list_id":     it.MatchedListID,
			"qty":         it.Qty,
			"unit":        it.Unit,
			"unit_price":  it.UnitPrice,
			"total_price": it.TotalPrice,
			"note":        it.ExtractedNote,
			"save_alias":  true,
		})
	}
	rApply := doReq(t, h, "POST", "/api/v1/nfce/apply", tok, map[string]interface{}{
		"mode":             "sync_cart",
		"access_key":       pr.AccessKey,
		"issued_at":        pr.IssuedAt,
		"total_brl":        pr.Totals["nfce_total"],
		"store_id":         pr.Store.ID,
		"store_cnpj":       pr.Store.CNPJ,
		"store_legal_name": pr.Store.LegalName,
		"uncheck_list_ids": []string{cafeListID},
		"items":            applyItems,
	})
	if rApply.Code != http.StatusOK {
		t.Fatalf("nfce apply sync_cart failed: %d %s", rApply.Code, rApply.Body.String())
	}

	// Cart total must match receipt total to the exact centavo (50.88)
	rDash := doReq(t, h, "GET", "/api/v1/dashboard", tok, nil)
	var dash struct {
		Stores      []Store `json:"stores"`
		CartSummary struct {
			CartTotalBRL float64 `json:"cart_total_brl"`
			CheckedItems int     `json:"checked_items"`
		} `json:"cart_summary"`
	}
	_ = json.Unmarshal(rDash.Body.Bytes(), &dash)
	if dash.CartSummary.CartTotalBRL != 50.88 || dash.CartSummary.CheckedItems != 4 {
		t.Fatalf("expected cart total 50.88 (4 items), got %+v", dash.CartSummary)
	}
	if len(dash.Stores) == 0 || dash.Stores[0].CNPJ != "93015006000113" {
		t.Fatalf("expected Zaffari CNPJ saved, got %+v", dash.Stores)
	}

	// Re-parse same receipt -> already_imported=true and match_method=alias
	rParse2 := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{
		"url":      "https://www.sefaz.rs.gov.br/NFCE/NFCE-COM.aspx?p=" + ak + "|2|1|1|XYZ",
		"raw_html": receiptHTML,
	})
	var pr2 NFCeParseResponse
	_ = json.Unmarshal(rParse2.Body.Bytes(), &pr2)
	if !pr2.AlreadyImported || pr2.Store.MatchedBy != "cnpj" {
		t.Fatalf("expected already_imported=true and store matched by cnpj, got imported=%v store=%+v", pr2.AlreadyImported, pr2.Store)
	}
	if pr2.Items[0].MatchMethod != "alias" || pr2.Items[0].MatchStatus != "ok" {
		t.Fatalf("expected alias + ok on re-parse, got %+v", pr2.Items[0])
	}

	// Second receipt applied with finish_trip
	rApply2 := doReq(t, h, "POST", "/api/v1/nfce/apply", tok, map[string]interface{}{
		"mode":             "finish_trip",
		"access_key":       "43261293015006000113650010000888881000088888",
		"issued_at":        "2026-12-20T15:00:00-03:00",
		"total_brl":        50.88,
		"store_id":         pr2.Store.ID,
		"store_cnpj":       pr2.Store.CNPJ,
		"store_legal_name": pr2.Store.LegalName,
		"items":            applyItems,
	})
	if rApply2.Code != http.StatusOK {
		t.Fatalf("nfce apply finish_trip failed: %d %s", rApply2.Code, rApply2.Body.String())
	}
	var res2 map[string]interface{}
	_ = json.Unmarshal(rApply2.Body.Bytes(), &res2)
	if res2["total_spent"] != 50.88 || res2["trip_id"] == "" {
		t.Fatalf("unexpected finish_trip response: %+v", res2)
	}
}

func TestNFCeValidateAlreadyFinishedTripNoDuplicate(t *testing.T) {
	app, h := setupTestApp(t)
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username":       "tester_val_trip",
		"display_name":   "Jhonatan",
		"password":       "SenhaForte123",
		"accept_terms":   true,
		"household_name": "Casa Validacao",
	})
	var reg struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)
	tok := reg.Token

	// Create store Zaffari
	rSt := doReq(t, h, "POST", "/api/v1/stores", tok, map[string]interface{}{"name": "Zaffari"})
	var st Store
	_ = json.Unmarshal(rSt.Body.Bytes(), &st)

	// Add Leite and Café, check both, finish trip -> cart is now empty
	rL := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{"name": "Leite", "unit": "L", "planned_qty": 2})
	var lRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rL.Body.Bytes(), &lRes)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+lRes.ID, tok, map[string]interface{}{"checked": true, "planned_qty": 2, "paid_unit_price": 5.00, "store_id": st.ID})

	rC := doReq(t, h, "POST", "/api/v1/list/items", tok, map[string]interface{}{"name": "Café", "unit": "un", "planned_qty": 1})
	var cRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rC.Body.Bytes(), &cRes)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+cRes.ID, tok, map[string]interface{}{"checked": true, "planned_qty": 1, "paid_unit_price": 18.00, "store_id": st.ID})

	todayStr := nowBRT().Format("2006-01-02")
	todayBR := nowBRT().Format("02/01/2006")
	rFin := doReq(t, h, "POST", "/api/v1/trips/finish", tok, map[string]interface{}{"store_id": st.ID, "purchased_at": todayStr})
	if rFin.Code != http.StatusOK {
		t.Fatalf("finish trip failed: %d %s", rFin.Code, rFin.Body.String())
	}
	var finRes struct {
		TripID string `json:"trip_id"`
	}
	_ = json.Unmarshal(rFin.Body.Bytes(), &finRes)
	origTripID := finRes.TripID

	// Now parse receipt from Zaffari on the same day with Leite (different price) + Amaciante (extra), without Café
	ak := "43261293015006000113650010000777771000077777"
	receiptHTML := `<html><body>
		<div id="u20">COMPANHIA ZAFFARI COMERCIO E INDUSTRIA</div>
		<div>CNPJ: 93.015.006/0001-13</div>
		<div>Emissão: ` + todayBR + ` 14:40:00</div>
		<table id="tabResult">
			<tr><td><span class="txtTit">LEITE UHT INT ELEGE 1L</span><span class="Rqtd">2</span><span class="RUN">UN</span><span class="RvlUnit">5,50</span></td><td><span class="valor">11,00</span></td></tr>
			<tr><td><span class="txtTit">AMAC DOWNY CONC 500ML</span><span class="Rqtd">1</span><span class="RUN">UN</span><span class="RvlUnit">15,90</span></td><td><span class="valor">15,90</span></td></tr>
		</table>
		<div id="totalNota"><span class="totalNumb txtMax">26,90</span></div>
	</body></html>`

	rParse := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{
		"url":      "https://www.sefaz.rs.gov.br/NFCE/NFCE-COM.aspx?p=" + ak + "|2|1|1|XYZ",
		"raw_html": receiptHTML,
	})
	if rParse.Code != http.StatusOK {
		t.Fatalf("nfce parse failed: %d %s", rParse.Code, rParse.Body.String())
	}
	var pr NFCeParseResponse
	_ = json.Unmarshal(rParse.Body.Bytes(), &pr)

	if pr.SuggestedMode != "validate_trip" || pr.SuggestedTripID != origTripID {
		t.Fatalf("expected SuggestedMode=validate_trip SuggestedTripID=%s, got mode=%q id=%q candidates=%+v", origTripID, pr.SuggestedMode, pr.SuggestedTripID, pr.CandidateTrips)
	}
	if len(pr.CandidateTrips) == 0 || pr.CandidateTrips[0].Score < 0.45 || len(pr.CandidateTrips[0].Items) != 2 {
		t.Fatalf("unexpected candidate trips: %+v", pr.CandidateTrips)
	}

	// Apply with mode=validate_trip
	var applyItems []map[string]interface{}
	for _, it := range pr.Items {
		applyItems = append(applyItems, map[string]interface{}{
			"action":      "apply",
			"raw_desc":    it.RawDesc,
			"raw_code":    it.RawCode,
			"item_id":     it.MatchedItemID,
			"new_name":    it.SuggestedNewName,
			"category":    it.SuggestedCategory,
			"qty":         it.Qty,
			"unit":        it.Unit,
			"unit_price":  it.UnitPrice,
			"total_price": it.TotalPrice,
			"note":        it.ExtractedNote,
			"save_alias":  true,
		})
	}
	rApply := doReq(t, h, "POST", "/api/v1/nfce/apply", tok, map[string]interface{}{
		"mode":             "validate_trip",
		"target_trip_id":   origTripID,
		"access_key":       pr.AccessKey,
		"issued_at":        pr.IssuedAt,
		"total_brl":        pr.Totals["nfce_total"],
		"store_id":         pr.Store.ID,
		"store_cnpj":       pr.Store.CNPJ,
		"store_legal_name": pr.Store.LegalName,
		"items":            applyItems,
	})
	if rApply.Code != http.StatusOK {
		t.Fatalf("nfce validate_trip failed: %d %s", rApply.Code, rApply.Body.String())
	}

	// Must still have EXACTLY 1 purchase_trips row (NO duplicate!)
	var tripCount, listCount int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM purchase_trips WHERE household_id = ?`, reg.HouseholdID).Scan(&tripCount)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM shopping_list_items WHERE household_id = ?`, reg.HouseholdID).Scan(&listCount)
	if tripCount != 1 {
		t.Fatalf("expected 1 purchase_trips row (no duplicate), got %d", tripCount)
	}
	if listCount != 0 {
		t.Fatalf("expected shopping_list_items to remain empty, got %d", listCount)
	}

	// GET /api/v1/trips/{origTripID} should show nfce_validated=true and total=26.90 with 2 items
	rTrip := doReq(t, h, "GET", "/api/v1/trips/"+origTripID, tok, nil)
	if rTrip.Code != http.StatusOK {
		t.Fatalf("get trip failed: %d %s", rTrip.Code, rTrip.Body.String())
	}
	var tripResp struct {
		Trip  TripSummary          `json:"trip"`
		Items []PurchaseHistoryRow `json:"items"`
	}
	_ = json.Unmarshal(rTrip.Body.Bytes(), &tripResp)
	if !tripResp.Trip.NFCeValidated || tripResp.Trip.TotalSpent != 26.90 || len(tripResp.Items) != 2 {
		t.Fatalf("unexpected validated trip response: %+v", tripResp)
	}
}

func TestTripDetailAndDeleteAndTenantIsolation(t *testing.T) {
	app, h := setupTestApp(t)

	// User A creates a trip
	rA := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "trip_a", "display_name": "Trip A", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Trip A",
	})
	var resA struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rA.Body.Bytes(), &resA)
	rAdd := doReq(t, h, "POST", "/api/v1/list/items", resA.Token, map[string]interface{}{"name": "Arroz", "unit": "kg", "planned_qty": 1})
	var addRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd.Body.Bytes(), &addRes)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, resA.Token, map[string]interface{}{"checked": true, "paid_unit_price": 24.50})
	rFin := doReq(t, h, "POST", "/api/v1/trips/finish", resA.Token, map[string]interface{}{"store_name": "Asun"})
	var finRes struct {
		TripID string `json:"trip_id"`
	}
	_ = json.Unmarshal(rFin.Body.Bytes(), &finRes)

	// Attach a fake nfce_import record to ensure DELETE cascades it
	_, _ = app.db.Exec(
		`INSERT INTO nfce_imports (id, household_id, access_key, trip_id, created_at) VALUES (?, ?, 'KEY123', ?, ?)`,
		newID("nfc"), resA.HouseholdID, finRes.TripID, nowBRT().Format(time.RFC3339),
	)

	// User B in separate household must get 404 on GET and DELETE
	rB := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "trip_b", "display_name": "Trip B", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Trip B",
	})
	var resB struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rB.Body.Bytes(), &resB)
	if rc := doReq(t, h, "GET", "/api/v1/trips/"+finRes.TripID, resB.Token, nil); rc.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant GET trip expected 404, got %d", rc.Code)
	}
	if rc := doReq(t, h, "DELETE", "/api/v1/trips/"+finRes.TripID, resB.Token, nil); rc.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant DELETE trip expected 404, got %d", rc.Code)
	}

	// Owner GET works
	rGet := doReq(t, h, "GET", "/api/v1/trips/"+finRes.TripID, resA.Token, nil)
	if rGet.Code != http.StatusOK {
		t.Fatalf("owner GET trip failed: %d %s", rGet.Code, rGet.Body.String())
	}
	var got struct {
		Trip  TripSummary          `json:"trip"`
		Items []PurchaseHistoryRow `json:"items"`
	}
	_ = json.Unmarshal(rGet.Body.Bytes(), &got)
	if got.Trip.StoreName != "Asun" || !got.Trip.NFCeValidated || len(got.Items) != 1 || got.Items[0].ItemName != "Arroz" {
		t.Fatalf("unexpected trip detail: %+v", got)
	}

	// Owner DELETE removes trip, purchase_history, and nfce_imports
	rDel := doReq(t, h, "DELETE", "/api/v1/trips/"+finRes.TripID, resA.Token, nil)
	if rDel.Code != http.StatusOK {
		t.Fatalf("owner DELETE trip failed: %d %s", rDel.Code, rDel.Body.String())
	}
	var cTrips, cHist, cImp int
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM purchase_trips WHERE id = ?`, finRes.TripID).Scan(&cTrips)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM purchase_history WHERE trip_id = ?`, finRes.TripID).Scan(&cHist)
	_ = app.db.QueryRow(`SELECT COUNT(*) FROM nfce_imports WHERE trip_id = ?`, finRes.TripID).Scan(&cImp)
	if cTrips != 0 || cHist != 0 || cImp != 0 {
		t.Fatalf("expected all rows deleted, got trips=%d hist=%d imp=%d", cTrips, cHist, cImp)
	}
}

func TestGeminiBoostAndVisionMock(t *testing.T) {
	app, h := setupTestApp(t)
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "tester_gem", "display_name": "GeminiUser", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Gemini",
	})
	var reg struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)
	tok := reg.Token

	// Seed a catalog item with a name that local heuristics won't easily match to "CR.A.P. XTR"
	catItemID, _, _, err := upsertCatalogItem(app.db, reg.HouseholdID, "Detergente Neutro Ypê", "Limpeza", "un", 1)
	if err != nil {
		t.Fatalf("seed catalog: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		w.Header().Set("Content-Type", "application/json")

		var reply string
		if strings.Contains(string(raw), "inlineData") {
			reply = `{"store_name":"MERCADO VISION","store_cnpj":"11222333000144","issued_at":"20/12/2026 15:10","total_brl":19.90,"items":[{"raw_desc":"LIMP MULTIUSO VEJA 500ML","qty":2,"unit":"UN","unit_price":9.95,"total_price":19.90}]}`
		} else {
			reply = `{"items":[{"index":0,"item_id":"` + catItemID + `","clean_name":"Detergente Neutro Ypê","category":"Limpeza","note":"500ml"},{"index":1,"item_id":null,"clean_name":"Creme de Avelã Nutella","category":"Mercearia","note":"350g"}]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"candidates": []map[string]interface{}{
				{"content": map[string]interface{}{
					"parts": []map[string]string{{"text": reply}},
				}},
			},
		})
	}))
	defer ts.Close()

	app.geminiAPIKey = "addon-default-key-123456"
	app.geminiBaseURL = ts.URL

	receiptHTML := `<html><body>
		<div id="u20">MERCADO TESTE</div>
		<table id="tabResult">
			<tr><td><span class="txtTit">D.N. Y 500</span><span class="Rqtd">1</span><span class="RUN">UN</span><span class="RvlUnit">3,50</span></td><td><span class="valor">3,50</span></td></tr>
			<tr><td><span class="txtTit">CR AV NTL 350</span><span class="Rqtd">1</span><span class="RUN">UN</span><span class="RvlUnit">24,90</span></td><td><span class="valor">24,90</span></td></tr>
		</table>
		<div id="totalNota"><span class="totalNumb txtMax">28,40</span></div>
	</body></html>`

	// 0a. External household MUST NOT consume the add-on's default Gemini key
	rNoKey := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{"raw_html": receiptHTML})
	if rNoKey.Code != http.StatusOK {
		t.Fatalf("parse without house key failed: %d %s", rNoKey.Code, rNoKey.Body.String())
	}
	var prNoKey NFCeParseResponse
	_ = json.Unmarshal(rNoKey.Body.Bytes(), &prNoKey)
	if prNoKey.GeminiUsed {
		t.Fatalf("external household must NOT use add-on default Gemini key!")
	}
	rImgNoKey := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{
		"image_base64": "data:image/jpeg;base64,/9j/4AAQSkZJRg==",
		"image_mime":   "image/jpeg",
	})
	if rImgNoKey.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for external household image OCR without own key, got %d %s", rImgNoKey.Code, rImgNoKey.Body.String())
	}

	// 0b. Default household (Casa Principal via X-API-Key) continues using add-on key
	reqMeDefault := httptest.NewRequest("GET", "/api/v1/me", nil)
	reqMeDefault.Header.Set("X-API-Key", app.internalKey)
	recMeDefault := httptest.NewRecorder()
	h.ServeHTTP(recMeDefault, reqMeDefault)
	var meDefault map[string]interface{}
	_ = json.Unmarshal(recMeDefault.Body.Bytes(), &meDefault)
	if meDefault["gemini_enabled"] != true || meDefault["gemini_source"] != "addon" {
		t.Fatalf("expected DefaultHouseholdID to use addon key, got enabled=%v source=%v", meDefault["gemini_enabled"], meDefault["gemini_source"])
	}

	// 0c. External household configures its OWN Gemini key -> masked in /api/v1/me
	rSetKey := doReq(t, h, "POST", "/api/v1/households/gemini-key", tok, map[string]interface{}{
		"gemini_api_key": "house-gemini-secret-key-1234",
	})
	if rSetKey.Code != http.StatusOK {
		t.Fatalf("set household gemini key failed: %d %s", rSetKey.Code, rSetKey.Body.String())
	}
	rMeExt := doReq(t, h, "GET", "/api/v1/me", tok, nil)
	var meExt map[string]interface{}
	_ = json.Unmarshal(rMeExt.Body.Bytes(), &meExt)
	if meExt["gemini_enabled"] != true || meExt["gemini_source"] != "household" {
		t.Fatalf("expected household gemini active, got enabled=%v source=%v", meExt["gemini_enabled"], meExt["gemini_source"])
	}
	if masked, _ := meExt["gemini_key_masked"].(string); masked == "" || strings.Contains(masked, "secret") {
		t.Fatalf("expected masked gemini key without raw secret, got %q", masked)
	}

	// 1. Test semantic boost + clean naming/category/note with household key
	rParse := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{"raw_html": receiptHTML})
	if rParse.Code != http.StatusOK {
		t.Fatalf("parse with gemini boost failed: %d %s", rParse.Code, rParse.Body.String())
	}
	var pr NFCeParseResponse
	_ = json.Unmarshal(rParse.Body.Bytes(), &pr)
	if !pr.GeminiUsed {
		t.Fatalf("expected GeminiUsed=true")
	}
	if pr.Items[0].MatchMethod != "gemini" || pr.Items[0].MatchedItemID != catItemID {
		t.Fatalf("expected item 0 matched by gemini to %s, got %+v", catItemID, pr.Items[0])
	}
	if pr.Items[1].SuggestedNewName != "Creme de Avelã Nutella" || pr.Items[1].SuggestedCategory != "Mercearia" || !pr.Items[1].GeminiCleaned {
		t.Fatalf("expected item 1 cleaned by gemini, got %+v", pr.Items[1])
	}

	// 2. Test Vision photo OCR
	rImg := doReq(t, h, "POST", "/api/v1/nfce/parse", tok, map[string]interface{}{
		"image_base64": "data:image/jpeg;base64,/9j/4AAQSkZJRg==",
		"image_mime":   "image/jpeg",
	})
	if rImg.Code != http.StatusOK {
		t.Fatalf("parse image_base64 failed: %d %s", rImg.Code, rImg.Body.String())
	}
	var prImg NFCeParseResponse
	_ = json.Unmarshal(rImg.Body.Bytes(), &prImg)
	if prImg.Layout != "gemini_vision" || !prImg.GeminiUsed || prImg.Totals["nfce_total"] != 19.90 || len(prImg.Items) != 1 {
		t.Fatalf("unexpected vision parse response: %+v", prImg)
	}
}

func TestHerbieTunnelNotification(t *testing.T) {
	app, h := setupTestApp(t)
	var received []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		received = append(received, payload["message"])
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer ts.Close()

	app.herbieAPIURL = ts.URL + "/api/send_telegram"
	app.notifyHerbieURL = true

	// Same URL twice -> deduped (sent once)
	app.tunnelMu.Lock()
	app.publicURL = "https://abc-123.trycloudflare.com"
	app.tunnelMu.Unlock()
	if _, err := app.notifyHerbieNewURL("https://abc-123.trycloudflare.com", false); err != nil {
		t.Fatalf("first notify failed: %v", err)
	}
	if _, err := app.notifyHerbieNewURL("https://abc-123.trycloudflare.com", false); err != nil {
		t.Fatalf("second notify failed: %v", err)
	}
	if len(received) != 1 || !strings.Contains(received[0], "https://abc-123.trycloudflare.com") {
		t.Fatalf("expected exactly 1 deduped message, got %d: %+v", len(received), received)
	}

	// New URL -> sent again
	app.tunnelMu.Lock()
	app.publicURL = "https://def-456.trycloudflare.com"
	app.tunnelMu.Unlock()
	if _, err := app.notifyHerbieNewURL("https://def-456.trycloudflare.com", false); err != nil {
		t.Fatalf("new URL notify failed: %v", err)
	}
	if len(received) != 2 || !strings.Contains(received[1], "https://def-456.trycloudflare.com") {
		t.Fatalf("expected 2 messages with new URL, got %+v", received)
	}

	// External household must get 403 on manual notify-herbie
	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "herbie_u", "display_name": "HerbieTest", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Herbie",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)
	rForceExt := doReq(t, h, "POST", "/api/v1/tunnel/notify-herbie", reg.Token, nil)
	if rForceExt.Code != http.StatusForbidden {
		t.Fatalf("external household expected 403 on notify-herbie, got %d %s", rForceExt.Code, rForceExt.Body.String())
	}

	// Default household (via X-API-Key) resends active URL on demand
	reqForce := httptest.NewRequest("POST", "/api/v1/tunnel/notify-herbie", nil)
	reqForce.Header.Set("X-API-Key", app.internalKey)
	recForce := httptest.NewRecorder()
	h.ServeHTTP(recForce, reqForce)
	if recForce.Code != http.StatusOK {
		t.Fatalf("manual notify-herbie for DefaultHouseholdID failed: %d %s", recForce.Code, recForce.Body.String())
	}
	if len(received) != 3 {
		t.Fatalf("expected 3 messages after manual resend, got %d", len(received))
	}
}

func TestFeedbackAndAnonymousAdminMetrics(t *testing.T) {
	app, h := setupTestApp(t)
	var mu sync.Mutex
	var gotTarget, gotMsg string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		gotTarget = payload["target"]
		gotMsg = payload["message"]
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer ts.Close()
	app.herbieAPIURL = ts.URL + "/api/send_telegram"

	// External household user registers and adds a private shopping item
	rExt := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "ext_tester", "display_name": "Testador Externo", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Secreta",
	})
	var extReg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rExt.Body.Bytes(), &extReg)
	_ = doReq(t, h, "POST", "/api/v1/list/items", extReg.Token, map[string]interface{}{
		"name": "ItemSuperPrivadoXYZ", "planned_qty": 1, "unit": "un",
	})

	// 1. Submit feedback (bug/idea) -> persists & notifies Herbie target="admin"
	rFB := doReq(t, h, "POST", "/api/v1/feedback", extReg.Token, map[string]interface{}{
		"kind":     "idea",
		"message":  "Seria ótimo exportar em CSV também!",
		"contact":  "@testador",
		"platform": "iOS PWA",
	})
	if rFB.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/feedback failed: %d %s", rFB.Code, rFB.Body.String())
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		ok := gotTarget != ""
		mu.Unlock()
		if ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	targetSnap, msgSnap := gotTarget, gotMsg
	mu.Unlock()
	if targetSnap != "admin" || !strings.Contains(msgSnap, "exportar em CSV") {
		t.Fatalf("expected Herbie admin feedback alert, got target=%q msg=%q", targetSnap, msgSnap)
	}

	// 2. External household MUST receive 403 on /api/v1/admin/metrics
	rMetricsExt := doReq(t, h, "GET", "/api/v1/admin/metrics", extReg.Token, nil)
	if rMetricsExt.Code != http.StatusForbidden {
		t.Fatalf("external user expected 403 on /api/v1/admin/metrics, got %d %s", rMetricsExt.Code, rMetricsExt.Body.String())
	}

	// 3. Instance owner (Casa Principal via X-API-Key) receives aggregate anonymous counts only
	reqM := httptest.NewRequest("GET", "/api/v1/admin/metrics", nil)
	reqM.Header.Set("X-API-Key", app.internalKey)
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, reqM)
	if recM.Code != http.StatusOK {
		t.Fatalf("admin metrics failed: %d %s", recM.Code, recM.Body.String())
	}
	rawBody := recM.Body.String()
	if strings.Contains(rawBody, "Casa Secreta") || strings.Contains(rawBody, "ItemSuperPrivadoXYZ") {
		t.Fatalf("privacy leak in /api/v1/admin/metrics: %s", rawBody)
	}
	var metrics struct {
		TotalHouseholds    int `json:"total_households"`
		ExternalHouseholds int `json:"external_households"`
		TotalUsers         int `json:"total_users"`
		FeedbackCount      int `json:"feedback_count"`
		RecentFeedback     []struct {
			Kind    string `json:"kind"`
			Message string `json:"message"`
		} `json:"recent_feedback"`
	}
	_ = json.Unmarshal(recM.Body.Bytes(), &metrics)
	if metrics.TotalHouseholds != 2 || metrics.ExternalHouseholds != 1 || metrics.TotalUsers != 1 || metrics.FeedbackCount != 1 || len(metrics.RecentFeedback) != 1 {
		t.Fatalf("unexpected metrics payload: %+v", metrics)
	}
}

func TestFixedPublicURLDisablesQuickTunnelAndDedupsRestart(t *testing.T) {
	app, _ := setupTestApp(t)
	tmpFile := filepath.Join(t.TempDir(), "smartcart_public_url.txt")

	var mu sync.Mutex
	var received []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]string
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		received = append(received, payload["message"])
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer ts.Close()

	app.herbieAPIURL = ts.URL + "/api/send_telegram"
	app.notifyHerbieURL = true
	app.publicURLFilePath = tmpFile
	app.fixedPublicURL = "https://compras.agfotografias.com.br"

	app.initPublicURL()

	// Must return immediately without spawning cloudflared
	done := make(chan struct{})
	go func() {
		app.startCloudflareTunnel(context.Background(), "8096")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("startCloudflareTunnel did not return immediately when fixedPublicURL is set")
	}

	if got := app.getPublicURL(); got != "https://compras.agfotografias.com.br" {
		t.Fatalf("expected fixed public URL, got %q", got)
	}
	raw, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatalf("expected public URL file to be written: %v", err)
	}
	if string(raw) != "https://compras.agfotografias.com.br\n" {
		t.Fatalf("unexpected file content: %q", string(raw))
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	n1 := len(received)
	mu.Unlock()
	if n1 != 1 {
		t.Fatalf("expected 1 initial Herbie notification, got %d", n1)
	}

	// Simulate restart: preloadLastNotifiedURL reads tmpFile and avoids re-notifying
	app2 := newApp(app.db, app.internalKey, false)
	app2.publicURLFilePath = tmpFile
	app2.preloadLastNotifiedURL()
	app2.fixedPublicURL = "https://compras.agfotografias.com.br"
	app2.herbieAPIURL = ts.URL + "/api/send_telegram"
	app2.notifyHerbieURL = true
	app2.initPublicURL()

	time.Sleep(200 * time.Millisecond)
	mu.Lock()
	n2 := len(received)
	mu.Unlock()
	if n2 != 1 {
		t.Fatalf("expected no duplicate Herbie notification after restart, got %d", n2)
	}
}

func doReqKey(t *testing.T, h http.Handler, method, path, key string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDynamicIABoTDetectionAndIngressScoping(t *testing.T) {
	t.Setenv("SUPERVISOR_TOKEN", "")
	app, h := setupTestApp(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/status" {
			_, _ = w.Write([]byte(`{"status":"Online","bot_name":"Jarvis","has_token":true}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer ts.Close()
	app.herbieAPIURL = ts.URL + "/api/send_telegram"
	app.notifyHerbieURL = true

	ingressMe := func(hh http.Handler) map[string]interface{} {
		req := httptest.NewRequest("GET", "/api/v1/me", nil)
		req.RemoteAddr = "127.0.0.1:4444"
		req.Header.Set("X-Ingress-Path", "/api/hassio_ingress/abc")
		rec := httptest.NewRecorder()
		hh.ServeHTTP(rec, req)
		var m map[string]interface{}
		_ = json.Unmarshal(rec.Body.Bytes(), &m)
		return m
	}
	m := ingressMe(h)
	if m["is_addon_ingress"] != true || m["iabot_available"] != true || m["iabot_name"] != "Jarvis" || m["herbie_notify_enabled"] != true {
		t.Fatalf("unexpected ingress /me: %+v", m)
	}

	rReg := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "web_user", "display_name": "Web", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Web",
	})
	var reg struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rReg.Body.Bytes(), &reg)
	rMe := doReq(t, h, "GET", "/api/v1/me", reg.Token, nil)
	var me map[string]interface{}
	_ = json.Unmarshal(rMe.Body.Bytes(), &me)
	if me["is_addon_ingress"] != false || me["herbie_notify_enabled"] != false {
		t.Fatalf("web user must not see addon-only features: %+v", me)
	}

	app2 := newApp(app.db, app.internalKey, true)
	app2.herbieAPIURL = ""
	m2 := ingressMe(app2.routes())
	if m2["iabot_available"] != false || m2["herbie_notify_enabled"] != false {
		t.Fatalf("expected no IABoT when not configured: %+v", m2)
	}
}

func TestFeedbackImagesDiagnosticsAndAdminDetail(t *testing.T) {
	app, h := setupTestApp(t)
	rExt := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "diag_user", "display_name": "Diag", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Diag",
	})
	var ext struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rExt.Body.Bytes(), &ext)

	rFB := doReq(t, h, "POST", "/api/v1/feedback", ext.Token, map[string]interface{}{
		"kind": "bug", "message": "Tela travou ao ler nota", "platform": "iOS PWA",
		"images":              []string{"data:image/jpeg;base64,/9j/4AAQSkZJRg=="},
		"include_diagnostics": true,
		"diagnostics": map[string]interface{}{
			"display_mode": "standalone_pwa",
			"events": []map[string]interface{}{
				{"t": "api", "method": "POST", "path": "nfce/parse", "status": 422, "error": "Bearer abc.def.ghi falhou"},
				{"t": "js_error", "msg": "TypeError: x is undefined AIzaSyFAKEFAKEFAKEFAKEFAKE12345"},
			},
		},
	})
	if rFB.Code != http.StatusCreated {
		t.Fatalf("feedback with image failed: %d %s", rFB.Code, rFB.Body.String())
	}
	var fbRes struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rFB.Body.Bytes(), &fbRes)

	// invalid image rejected
	rBad := doReq(t, h, "POST", "/api/v1/feedback", ext.Token, map[string]interface{}{
		"kind": "bug", "message": "teste", "images": []string{"data:text/html;base64,AAAA"},
	})
	if rBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-image attachment, got %d", rBad.Code)
	}

	if rc := doReq(t, h, "GET", "/api/v1/admin/feedback/"+fbRes.ID, ext.Token, nil); rc.Code != http.StatusForbidden {
		t.Fatalf("external expected 403 on feedback detail, got %d", rc.Code)
	}

	rM := doReqKey(t, h, "GET", "/api/v1/admin/metrics", app.internalKey, nil)
	var met struct {
		Recent []struct {
			ImagesCount int  `json:"images_count"`
			HasDiag     bool `json:"has_diagnostics"`
		} `json:"recent_feedback"`
	}
	_ = json.Unmarshal(rM.Body.Bytes(), &met)
	if len(met.Recent) != 1 || met.Recent[0].ImagesCount != 1 || !met.Recent[0].HasDiag {
		t.Fatalf("unexpected metrics feedback summary: %s", rM.Body.String())
	}

	rD := doReqKey(t, h, "GET", "/api/v1/admin/feedback/"+fbRes.ID, app.internalKey, nil)
	if rD.Code != http.StatusOK {
		t.Fatalf("admin detail failed: %d %s", rD.Code, rD.Body.String())
	}
	body := rD.Body.String()
	if strings.Contains(body, "AIzaSyFAKE") || strings.Contains(body, "abc.def.ghi") {
		t.Fatalf("secrets leaked in diagnostics: %s", body)
	}
	var det struct {
		Images      []string               `json:"images"`
		Diagnostics map[string]interface{} `json:"diagnostics"`
	}
	_ = json.Unmarshal(rD.Body.Bytes(), &det)
	if len(det.Images) != 1 || det.Diagnostics["client"] == nil || det.Diagnostics["server"] == nil {
		t.Fatalf("unexpected detail payload: %s", body)
	}
	if _, ok := det.Diagnostics["recent_audit_logs"]; !ok {
		t.Fatalf("missing recent_audit_logs")
	}

	if rDel := doReqKey(t, h, "DELETE", "/api/v1/admin/feedback/"+fbRes.ID, app.internalKey, nil); rDel.Code != http.StatusOK {
		t.Fatalf("delete failed: %d", rDel.Code)
	}
	if rGone := doReqKey(t, h, "GET", "/api/v1/admin/feedback/"+fbRes.ID, app.internalKey, nil); rGone.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", rGone.Code)
	}
}

func TestEditListTripCatalogItemsAndAliases(t *testing.T) {
	app, h := setupTestApp(t)

	// Register House A and House B (for multi-tenant checks)
	rA := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "edit_a", "display_name": "EditA", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Edit A",
	})
	var resA struct {
		Token       string `json:"token"`
		HouseholdID string `json:"household_id"`
	}
	_ = json.Unmarshal(rA.Body.Bytes(), &resA)

	rB := doReq(t, h, "POST", "/api/v1/auth/register", "", map[string]interface{}{
		"username": "edit_b", "display_name": "EditB", "password": "SenhaForte123", "accept_terms": true, "household_name": "Casa Edit B",
	})
	var resB struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rB.Body.Bytes(), &resB)

	// Seed a second catalog item for linking
	altCatID, _, _, err := upsertCatalogItem(app.db, resA.HouseholdID, "Café Torrado", "Mercearia", "g", 500)
	if err != nil {
		t.Fatalf("seed altCat: %v", err)
	}

	// 1. Add pending list item & edit it (rename, qty, unit, note, alias) WITHOUT checking it
	rAdd := doReq(t, h, "POST", "/api/v1/list/items", resA.Token, map[string]interface{}{
		"name": "Cafezinho", "planned_qty": 1, "unit": "un",
	})
	var addRes struct {
		ID   string               `json:"id"`
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rAdd.Body.Bytes(), &addRes)

	rEd1 := doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, resA.Token, map[string]interface{}{
		"name":           "Café Gourmet",
		"rename_catalog": true,
		"category":       "Mercearia",
		"planned_qty":    2,
		"unit":           "pct",
		"pack_size":      500,
		"note":           "Moído fino",
		"alias_text":     "CAFE GOURM 500G",
	})
	if rEd1.Code != http.StatusOK {
		t.Fatalf("edit pending list item failed: %d %s", rEd1.Code, rEd1.Body.String())
	}
	var ed1 struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rEd1.Body.Bytes(), &ed1)
	if ed1.Item.Checked || ed1.Item.Name != "Café Gourmet" || ed1.Item.PlannedQty != 2 || ed1.Item.Unit != "pct" || ed1.Item.Note != "Moído fino" {
		t.Fatalf("unexpected edited pending item: %+v", ed1.Item)
	}

	// Verify alias appears in dashboard
	rDash := doReq(t, h, "GET", "/api/v1/dashboard", resA.Token, nil)
	var dash struct {
		Aliases []NFCeAliasView `json:"aliases"`
	}
	_ = json.Unmarshal(rDash.Body.Bytes(), &dash)
	if len(dash.Aliases) != 1 || dash.Aliases[0].ItemID != ed1.Item.ItemID {
		t.Fatalf("expected 1 alias for %s, got %+v", ed1.Item.ItemID, dash.Aliases)
	}
	aliasID := dash.Aliases[0].ID

	// 2. Relink list item to altCatID
	rEd2 := doReq(t, h, "PATCH", "/api/v1/list/items/"+addRes.ID, resA.Token, map[string]interface{}{
		"item_id": altCatID,
		"checked": true, "paid_unit_price": 18.50,
	})
	if rEd2.Code != http.StatusOK {
		t.Fatalf("relink list item failed: %d %s", rEd2.Code, rEd2.Body.String())
	}
	var ed2 struct {
		Item ShoppingListItemView `json:"item"`
	}
	_ = json.Unmarshal(rEd2.Body.Bytes(), &ed2)
	if ed2.Item.ItemID != altCatID || ed2.Item.Name != "Café Torrado" || ed2.Item.PaidTotalPrice != 37.00 {
		t.Fatalf("unexpected relinked item: %+v", ed2.Item)
	}

	// Add a second item to cart & finish trip
	rAdd2 := doReq(t, h, "POST", "/api/v1/list/items", resA.Token, map[string]interface{}{
		"name": "Leite Integral", "planned_qty": 1, "unit": "L",
	})
	var add2 struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rAdd2.Body.Bytes(), &add2)
	_ = doReq(t, h, "PATCH", "/api/v1/list/items/"+add2.ID, resA.Token, map[string]interface{}{
		"checked": true, "paid_unit_price": 5.00,
	})
	rFin := doReq(t, h, "POST", "/api/v1/trips/finish", resA.Token, map[string]interface{}{"store_name": "Zaffari"})
	var fin struct {
		TripID string `json:"trip_id"`
	}
	_ = json.Unmarshal(rFin.Body.Bytes(), &fin)

	// Load trip detail
	rTr := doReq(t, h, "GET", "/api/v1/trips/"+fin.TripID, resA.Token, nil)
	var tr struct {
		Trip  TripSummary          `json:"trip"`
		Items []PurchaseHistoryRow `json:"items"`
	}
	_ = json.Unmarshal(rTr.Body.Bytes(), &tr)
	if len(tr.Items) != 2 {
		t.Fatalf("expected 2 trip items, got %d", len(tr.Items))
	}
	histCoffee := tr.Items[0]
	histMilk := tr.Items[1]
	if histCoffee.ItemID != altCatID {
		histCoffee, histMilk = histMilk, histCoffee
	}

	// Multi-tenant isolation: House B gets 404
	if rc := doReq(t, h, "PATCH", "/api/v1/trips/"+fin.TripID+"/items/"+histCoffee.ID, resB.Token, map[string]interface{}{"qty": 9}); rc.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant PATCH trip item expected 404, got %d", rc.Code)
	}
	if rc := doReq(t, h, "DELETE", "/api/v1/trips/"+fin.TripID+"/items/"+histCoffee.ID, resB.Token, nil); rc.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant DELETE trip item expected 404, got %d", rc.Code)
	}

	// 3. Edit bought item (change qty, price, note, alias) -> recalculates trip total
	rTE := doReq(t, h, "PATCH", "/api/v1/trips/"+fin.TripID+"/items/"+histCoffee.ID, resA.Token, map[string]interface{}{
		"qty":        3,
		"unit_price": 20.00,
		"note":       "Pacote azul",
		"alias_text": "CAFE TORR 500G",
	})
	if rTE.Code != http.StatusOK {
		t.Fatalf("PATCH trip item failed: %d %s", rTE.Code, rTE.Body.String())
	}
	var teRes struct {
		TripTotal float64 `json:"trip_total"`
		Count     int     `json:"trip_items_count"`
	}
	_ = json.Unmarshal(rTE.Body.Bytes(), &teRes)
	if teRes.TripTotal != 65.00 || teRes.Count != 2 {
		t.Fatalf("expected trip_total=65.00 count=2, got %+v", teRes)
	}

	// 4. Delete one trip item -> recalculates total to 60.00
	rTD := doReq(t, h, "DELETE", "/api/v1/trips/"+fin.TripID+"/items/"+histMilk.ID, resA.Token, nil)
	if rTD.Code != http.StatusOK {
		t.Fatalf("DELETE trip item failed: %d %s", rTD.Code, rTD.Body.String())
	}
	var tdRes struct {
		TripDeleted bool    `json:"trip_deleted"`
		TripTotal   float64 `json:"trip_total"`
	}
	_ = json.Unmarshal(rTD.Body.Bytes(), &tdRes)
	if tdRes.TripDeleted || tdRes.TripTotal != 60.00 {
		t.Fatalf("expected trip_deleted=false trip_total=60.00, got %+v", tdRes)
	}

	// 5. Delete last trip item -> deletes trip
	rTD2 := doReq(t, h, "DELETE", "/api/v1/trips/"+fin.TripID+"/items/"+histCoffee.ID, resA.Token, nil)
	var tdRes2 struct {
		TripDeleted bool `json:"trip_deleted"`
	}
	_ = json.Unmarshal(rTD2.Body.Bytes(), &tdRes2)
	if !tdRes2.TripDeleted {
		t.Fatalf("expected trip_deleted=true after deleting last item")
	}

	// 6. Edit catalog item & conflict check
	rCat := doReq(t, h, "PATCH", "/api/v1/catalog/"+altCatID, resA.Token, map[string]interface{}{
		"name": "Café Torrado Especial", "category": "Bebidas", "default_unit": "kg", "default_pack_size": 1, "default_note": "Grãos",
	})
	if rCat.Code != http.StatusOK {
		t.Fatalf("PATCH catalog failed: %d %s", rCat.Code, rCat.Body.String())
	}
	rCatDup := doReq(t, h, "PATCH", "/api/v1/catalog/"+altCatID, resA.Token, map[string]interface{}{"name": "Café Gourmet"})
	if rCatDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict renaming catalog to existing name, got %d", rCatDup.Code)
	}

	// 7. Delete alias & check 404 on repeat
	if rc := doReq(t, h, "DELETE", "/api/v1/aliases/"+aliasID, resA.Token, nil); rc.Code != http.StatusOK {
		t.Fatalf("DELETE alias failed: %d", rc.Code)
	}
	if rc := doReq(t, h, "DELETE", "/api/v1/aliases/"+aliasID, resA.Token, nil); rc.Code != http.StatusNotFound {
		t.Fatalf("repeat DELETE alias expected 404, got %d", rc.Code)
	}
}
