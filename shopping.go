package main

import (
	"database/sql"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

type Store struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CNPJ      string `json:"cnpj,omitempty"`
	LegalName string `json:"legal_name,omitempty"`
	CreatedAt string `json:"created_at"`
}

type NFCeAliasView struct {
	ID          string `json:"id"`
	ItemID      string `json:"item_id"`
	RawDescNorm string `json:"raw_desc_norm"`
	DefaultNote string `json:"default_note,omitempty"`
}

func loadAliases(db *sql.DB, householdID string) []NFCeAliasView {
	rows, err := db.Query(
		`SELECT id, item_id, raw_desc_norm, default_note FROM nfce_aliases WHERE household_id = ? ORDER BY raw_desc_norm ASC`,
		householdID,
	)
	if err != nil {
		return []NFCeAliasView{}
	}
	defer rows.Close()
	out := make([]NFCeAliasView, 0)
	for rows.Next() {
		var a NFCeAliasView
		if err := rows.Scan(&a.ID, &a.ItemID, &a.RawDescNorm, &a.DefaultNote); err == nil {
			out = append(out, a)
		}
	}
	return out
}

func upsertAliasInExec(execer interface {
	Exec(string, ...interface{}) (sql.Result, error)
}, householdID, itemID, aliasText, defaultNote string) {
	normDesc := normPT(aliasText)
	if normDesc == "" || strings.TrimSpace(itemID) == "" {
		return
	}
	_, _ = execer.Exec(
		`INSERT INTO nfce_aliases (id, household_id, raw_desc_norm, raw_code, item_id, default_note, created_at)
		 VALUES (?, ?, ?, '', ?, ?, ?)
		 ON CONFLICT(household_id, raw_desc_norm) DO UPDATE SET
		   item_id = excluded.item_id,
		   default_note = CASE WHEN excluded.default_note <> '' THEN excluded.default_note ELSE nfce_aliases.default_note END`,
		newID("al"), householdID, normDesc, itemID, strings.TrimSpace(defaultNote), nowBRT().Format(time.RFC3339),
	)
}

func resolveEditedItemTarget(tx *sql.Tx, householdID, curItemID string, reqItemID, reqName, reqCategory *string, renameCatalog bool, unit string, pack float64) (string, error) {
	targetItemID := curItemID
	createNew := false
	if reqItemID != nil {
		ri := strings.TrimSpace(*reqItemID)
		if ri == "__new__" {
			createNew = true
		} else if ri != "" && ri != curItemID {
			var found string
			if err := tx.QueryRow(`SELECT id FROM catalog_items WHERE id = ? AND household_id = ?`, ri, householdID).Scan(&found); err != nil {
				return "", fmt.Errorf("item de catálogo selecionado não encontrado nesta Casa")
			}
			targetItemID = found
		}
	}

	if reqName != nil {
		cleanName := strings.TrimSpace(strings.Join(strings.Fields(*reqName), " "))
		if cleanName != "" {
			if targetItemID == curItemID && renameCatalog && !createNew {
				var otherID string
				err := tx.QueryRow(
					`SELECT id FROM catalog_items WHERE household_id = ? AND LOWER(name) = LOWER(?) AND id != ?`,
					householdID, cleanName, curItemID,
				).Scan(&otherID)
				if err == nil && otherID != "" {
					targetItemID = otherID
				} else {
					if _, err := tx.Exec(`UPDATE catalog_items SET name = ? WHERE id = ? AND household_id = ?`, cleanName, curItemID, householdID); err != nil {
						return "", fmt.Errorf("erro ao renomear item no catálogo: %w", err)
					}
				}
			} else {
				var existingID string
				err := tx.QueryRow(
					`SELECT id FROM catalog_items WHERE household_id = ? AND LOWER(name) = LOWER(?)`,
					householdID, cleanName,
				).Scan(&existingID)
				if err == nil && existingID != "" {
					targetItemID = existingID
				} else {
					cleanCat := "Geral"
					if reqCategory != nil && strings.TrimSpace(*reqCategory) != "" {
						cleanCat = strings.TrimSpace(*reqCategory)
					}
					cleanUnit := normalizeUnitLabel(unit)
					if pack <= 0 {
						pack = 1
					}
					newCatID := newID("cat")
					if _, err := tx.Exec(
						`INSERT INTO catalog_items (id, household_id, name, category, default_unit, default_pack_size, created_at)
						 VALUES (?, ?, ?, ?, ?, ?, ?)`,
						newCatID, householdID, cleanName, cleanCat, cleanUnit, pack, nowBRT().Format(time.RFC3339),
					); err != nil {
						return "", fmt.Errorf("erro ao criar item no catálogo: %w", err)
					}
					targetItemID = newCatID
				}
			}
		}
	}

	if reqCategory != nil && strings.TrimSpace(*reqCategory) != "" {
		_, _ = tx.Exec(`UPDATE catalog_items SET category = ? WHERE id = ? AND household_id = ?`, strings.TrimSpace(*reqCategory), targetItemID, householdID)
	}
	return targetItemID, nil
}

type ShoppingListItemView struct {
	ID                  string  `json:"id"`
	ItemID              string  `json:"item_id"`
	Name                string  `json:"name"`
	Category            string  `json:"category"`
	PlannedQty          float64 `json:"planned_qty"`
	Unit                string  `json:"unit"`
	PackSize            float64 `json:"pack_size"`
	Note                string  `json:"note"`
	Checked             bool    `json:"checked"`
	PaidUnitPrice       float64 `json:"paid_unit_price"`
	PaidTotalPrice      float64 `json:"paid_total_price"`
	StoreID             string  `json:"store_id"`
	CheckedAt           string  `json:"checked_at"`
	AddedBy             string  `json:"added_by"`
	LastPrice           float64 `json:"last_price"`
	LastUnit            string  `json:"last_unit"`
	LastPackSize        float64 `json:"last_pack_size"`
	LastNormalizedPrice float64 `json:"last_normalized_price"`
	LastNormalizedBase  string  `json:"last_normalized_base"`
	LastStoreName       string  `json:"last_store_name"`
	LastNote            string  `json:"last_note"`
	DaysSinceLast       int     `json:"days_since_last"`
	AvgDurationDays     int     `json:"avg_duration_days"`
	ReplenishStatus     string  `json:"replenish_status"`
	PriceDiffPct        float64 `json:"price_diff_pct"`
	NormDiffPct         float64 `json:"norm_diff_pct"`
}

func loadStores(db *sql.DB, householdID string) ([]Store, error) {
	rows, err := db.Query(`SELECT id, name, cnpj, legal_name, created_at FROM stores WHERE household_id = ? ORDER BY name ASC`, householdID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Store
	for rows.Next() {
		var s Store
		if err := rows.Scan(&s.ID, &s.Name, &s.CNPJ, &s.LegalName, &s.CreatedAt); err == nil {
			out = append(out, s)
		}
	}
	return out, nil
}

func loadActiveList(db *sql.DB, householdID string) ([]ShoppingListItemView, error) {
	_, catMap, err := computeCatalogStats(db, householdID, nowBRT())
	if err != nil {
		return nil, err
	}

	rows, err := db.Query(
		`SELECT s.id, s.item_id, c.name, c.category, s.planned_qty, s.unit, s.pack_size, s.note,
		        s.checked, s.paid_unit_price, s.paid_total_price, s.store_id, s.checked_at, s.added_by
		 FROM shopping_list_items s
		 JOIN catalog_items c ON c.id = s.item_id AND c.household_id = s.household_id
		 WHERE s.household_id = ?
		 ORDER BY s.checked ASC, s.created_at DESC`,
		householdID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []ShoppingListItemView
	for rows.Next() {
		var it ShoppingListItemView
		var chk int
		if err := rows.Scan(
			&it.ID, &it.ItemID, &it.Name, &it.Category, &it.PlannedQty, &it.Unit, &it.PackSize, &it.Note,
			&chk, &it.PaidUnitPrice, &it.PaidTotalPrice, &it.StoreID, &it.CheckedAt, &it.AddedBy,
		); err != nil {
			continue
		}
		it.Checked = chk == 1
		if stat, ok := catMap[it.ItemID]; ok {
			it.LastPrice = stat.LastPrice
			it.LastUnit = stat.LastUnit
			it.LastPackSize = stat.LastPackSize
			it.LastNormalizedPrice = stat.LastNormalizedPrice
			it.LastNormalizedBase = stat.LastNormalizedBase
			it.LastStoreName = stat.LastStoreName
			it.LastNote = stat.LastNote
			it.DaysSinceLast = stat.DaysSinceLast
			it.AvgDurationDays = stat.AvgDurationDays
			it.ReplenishStatus = stat.ReplenishStatus

			if it.PaidUnitPrice > 0 && stat.LastPrice > 0 {
				it.PriceDiffPct = round1(((it.PaidUnitPrice - stat.LastPrice) / stat.LastPrice) * 100.0)
			}
			if it.PaidUnitPrice > 0 && stat.LastNormalizedPrice > 0 {
				curNorm, curBase := computeNormalizedPrice(it.PaidUnitPrice, it.PackSize, it.Unit)
				if curBase == stat.LastNormalizedBase {
					it.NormDiffPct = round1(((curNorm - stat.LastNormalizedPrice) / stat.LastNormalizedPrice) * 100.0)
				}
			}
		}
		items = append(items, it)
	}
	return items, nil
}

func upsertCatalogItem(db *sql.DB, householdID, name, category, unit string, packSize float64) (string, string, float64, error) {
	cleanName := strings.TrimSpace(strings.Join(strings.Fields(name), " "))
	if cleanName == "" {
		return "", "", 1, fmt.Errorf("nome do item vazio")
	}
	cleanCat := strings.TrimSpace(category)
	if cleanCat == "" {
		cleanCat = "Geral"
	}
	cleanUnit := normalizeUnitLabel(unit)
	if packSize <= 0 {
		packSize = 1
	}

	var id, existingUnit string
	var existingPack float64
	err := db.QueryRow(
		`SELECT id, default_unit, default_pack_size FROM catalog_items WHERE household_id = ? AND LOWER(name) = LOWER(?)`,
		householdID, cleanName,
	).Scan(&id, &existingUnit, &existingPack)
	if err == nil {
		if unit == "" {
			cleanUnit = existingUnit
		}
		if packSize == 1 && existingPack > 1 {
			packSize = existingPack
		}
		_, _ = db.Exec(
			`UPDATE catalog_items SET default_unit = ?, default_pack_size = ? WHERE id = ? AND household_id = ?`,
			cleanUnit, packSize, id, householdID,
		)
		return id, cleanUnit, packSize, nil
	}

	id = newID("cat")
	_, err = db.Exec(
		`INSERT INTO catalog_items (id, household_id, name, category, default_unit, default_pack_size, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, householdID, cleanName, cleanCat, cleanUnit, packSize, nowBRT().Format(time.RFC3339),
	)
	if err != nil {
		return "", "", 1, err
	}
	return id, cleanUnit, packSize, nil
}

func (app *App) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	stores, err := loadStores(app.db, ctx.HouseholdID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao carregar mercados")
		return
	}
	activeList, err := loadActiveList(app.db, ctx.HouseholdID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao carregar lista")
		return
	}
	analytics, _ := computeMarketIntelligence(app.db, ctx.HouseholdID, nowBRT())

	onListIDs := make(map[string]bool, len(activeList))
	var checkedCount, uncheckedCount int
	var cartTotal float64
	for _, it := range activeList {
		onListIDs[it.ItemID] = true
		if it.Checked {
			checkedCount++
			cartTotal = round2(cartTotal + it.PaidTotalPrice)
		} else {
			uncheckedCount++
		}
	}

	var suggestions []CatalogItemView
	for _, c := range analytics.CatalogForecast {
		if !onListIDs[c.ID] && (c.ReplenishStatus == "overdue" || c.ReplenishStatus == "soon") {
			suggestions = append(suggestions, c)
		}
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"household_id":          ctx.HouseholdID,
		"household_name":        ctx.HouseholdName,
		"user_name":             ctx.DisplayName,
		"stores":                stores,
		"active_list":           activeList,
		"catalog":               analytics.CatalogForecast,
		"aliases":               loadAliases(app.db, ctx.HouseholdID),
		"replenish_suggestions": suggestions,
		"cart_summary": map[string]interface{}{
			"total_items":     len(activeList),
			"unchecked_items": uncheckedCount,
			"checked_items":   checkedCount,
			"cart_total_brl":  cartTotal,
		},
		"quick_stats": map[string]interface{}{
			"month_spend_brl":     analytics.MonthSpendBRL,
			"annual_forecast_brl": analytics.AnnualForecastBRL,
			"best_store":          analytics.BestStore,
			"best_weekday":        analytics.BestWeekday,
		},
	})
}

func (app *App) handleStores(w http.ResponseWriter, r *http.Request) {
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		stores, err := loadStores(app.db, ctx.HouseholdID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao listar mercados")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"stores": stores})
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	name := strings.TrimSpace(strings.Join(strings.Fields(req.Name), " "))
	if name == "" {
		writeErr(w, http.StatusBadRequest, "Informe o nome do mercado")
		return
	}

	var existing Store
	err := app.db.QueryRow(
		`SELECT id, name, created_at FROM stores WHERE household_id = ? AND LOWER(name) = LOWER(?)`,
		ctx.HouseholdID, name,
	).Scan(&existing.ID, &existing.Name, &existing.CreatedAt)
	if err == nil {
		writeJSON(w, http.StatusOK, existing)
		return
	}

	st := Store{ID: newID("st"), Name: name, CreatedAt: nowBRT().Format(time.RFC3339)}
	if _, err := app.db.Exec(
		`INSERT INTO stores (id, household_id, name, created_at) VALUES (?, ?, ?, ?)`,
		st.ID, ctx.HouseholdID, st.Name, st.CreatedAt,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao salvar mercado")
		return
	}
	writeJSON(w, http.StatusCreated, st)
}

func (app *App) handleStoreByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/stores/")
	id = strings.TrimSpace(strings.Split(id, "/")[0])
	if id == "" {
		writeErr(w, http.StatusBadRequest, "ID do mercado inválido")
		return
	}

	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	var curName string
	if err := app.db.QueryRow(`SELECT name FROM stores WHERE id = ? AND household_id = ?`, id, ctx.HouseholdID).Scan(&curName); err != nil {
		writeErr(w, http.StatusNotFound, "Mercado não encontrado nesta Casa")
		return
	}

	if r.Method == http.MethodDelete {
		tx, err := app.db.Begin()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
			return
		}
		defer func() { _ = tx.Rollback() }()

		_, _ = tx.Exec(`UPDATE shopping_list_items SET store_id = '' WHERE store_id = ? AND household_id = ?`, id, ctx.HouseholdID)
		if _, err := tx.Exec(`DELETE FROM stores WHERE id = ? AND household_id = ?`, id, ctx.HouseholdID); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao excluir mercado")
			return
		}
		if err := tx.Commit(); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao confirmar exclusão")
			return
		}
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "STORE_DELETED", fmt.Sprintf("Mercado '%s' removido", curName))
		if ctx.HouseholdID == DefaultHouseholdID {
			go app.pushHASensor()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "deleted"})
		return
	}

	if r.Method != http.MethodPatch && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	newName := strings.TrimSpace(strings.Join(strings.Fields(req.Name), " "))
	if newName == "" {
		writeErr(w, http.StatusBadRequest, "Informe o novo nome do mercado")
		return
	}

	var dupCount int
	_ = app.db.QueryRow(
		`SELECT COUNT(*) FROM stores WHERE household_id = ? AND LOWER(name) = LOWER(?) AND id != ?`,
		ctx.HouseholdID, newName, id,
	).Scan(&dupCount)
	if dupCount > 0 {
		writeErr(w, http.StatusConflict, "Já existe outro mercado com esse nome nesta Casa.")
		return
	}

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`UPDATE stores SET name = ? WHERE id = ? AND household_id = ?`, newName, id, ctx.HouseholdID); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao renomear mercado")
		return
	}
	_, _ = tx.Exec(`UPDATE purchase_trips SET store_name = ? WHERE store_id = ? AND household_id = ?`, newName, id, ctx.HouseholdID)
	_, _ = tx.Exec(`UPDATE purchase_history SET store_name = ? WHERE store_id = ? AND household_id = ?`, newName, id, ctx.HouseholdID)

	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao confirmar alteração")
		return
	}

	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "STORE_RENAMED", fmt.Sprintf("Mercado '%s' -> '%s'", curName, newName))
	if ctx.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ok",
		"store":  map[string]interface{}{"id": id, "name": newName},
	})
}

func (app *App) handleCatalog(w http.ResponseWriter, r *http.Request) {
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		cat, _, err := computeCatalogStats(app.db, ctx.HouseholdID, nowBRT())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao carregar catálogo")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"items": cat})
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	var req struct {
		Name     string  `json:"name"`
		Category string  `json:"category"`
		Unit     string  `json:"unit"`
		PackSize float64 `json:"pack_size"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	id, unit, pack, err := upsertCatalogItem(app.db, ctx.HouseholdID, req.Name, req.Category, req.Unit, req.PackSize)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"id": id, "unit": unit, "pack_size": pack})
}

func (app *App) handleCatalogByID(w http.ResponseWriter, r *http.Request) {
	itemID := strings.TrimPrefix(r.URL.Path, "/api/v1/catalog/")
	itemID = strings.TrimSpace(strings.Split(itemID, "/")[0])
	if itemID == "" {
		writeErr(w, http.StatusBadRequest, "ID do item inválido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPatch && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}

	var curName, curCat, curUnit, curNote string
	var curPack float64
	if err := app.db.QueryRow(
		`SELECT name, category, default_unit, default_pack_size, default_note
		 FROM catalog_items WHERE id = ? AND household_id = ?`,
		itemID, ctx.HouseholdID,
	).Scan(&curName, &curCat, &curUnit, &curPack, &curNote); err != nil {
		writeErr(w, http.StatusNotFound, "Item do catálogo não encontrado nesta Casa")
		return
	}

	var req struct {
		Name            *string  `json:"name"`
		Category        *string  `json:"category"`
		DefaultUnit     *string  `json:"default_unit"`
		Unit            *string  `json:"unit"`
		DefaultPackSize *float64 `json:"default_pack_size"`
		PackSize        *float64 `json:"pack_size"`
		DefaultNote     *string  `json:"default_note"`
		Note            *string  `json:"note"`
		AliasText       *string  `json:"alias_text"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	newName := curName
	if req.Name != nil {
		n := strings.TrimSpace(strings.Join(strings.Fields(*req.Name), " "))
		if n == "" {
			writeErr(w, http.StatusBadRequest, "Informe o nome do item.")
			return
		}
		var dup int
		_ = app.db.QueryRow(
			`SELECT COUNT(*) FROM catalog_items WHERE household_id = ? AND LOWER(name) = LOWER(?) AND id != ?`,
			ctx.HouseholdID, n, itemID,
		).Scan(&dup)
		if dup > 0 {
			writeErr(w, http.StatusConflict, "Já existe outro item com este nome no catálogo.")
			return
		}
		newName = n
	}
	if req.Category != nil && strings.TrimSpace(*req.Category) != "" {
		curCat = strings.TrimSpace(*req.Category)
	}
	if req.DefaultUnit != nil && strings.TrimSpace(*req.DefaultUnit) != "" {
		curUnit = normalizeUnitLabel(*req.DefaultUnit)
	} else if req.Unit != nil && strings.TrimSpace(*req.Unit) != "" {
		curUnit = normalizeUnitLabel(*req.Unit)
	}
	if req.DefaultPackSize != nil && *req.DefaultPackSize > 0 {
		curPack = *req.DefaultPackSize
	} else if req.PackSize != nil && *req.PackSize > 0 {
		curPack = *req.PackSize
	}
	if req.DefaultNote != nil {
		curNote = strings.TrimSpace(*req.DefaultNote)
	} else if req.Note != nil {
		curNote = strings.TrimSpace(*req.Note)
	}

	if _, err := app.db.Exec(
		`UPDATE catalog_items SET name = ?, category = ?, default_unit = ?, default_pack_size = ?, default_note = ?
		 WHERE id = ? AND household_id = ?`,
		newName, curCat, curUnit, curPack, curNote, itemID, ctx.HouseholdID,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao atualizar item do catálogo")
		return
	}
	if req.AliasText != nil && strings.TrimSpace(*req.AliasText) != "" {
		upsertAliasInExec(app.db, ctx.HouseholdID, itemID, *req.AliasText, curNote)
	}
	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "CATALOG_ITEM_EDITED", fmt.Sprintf("%s -> %s (%s)", curName, newName, curCat))
	if ctx.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status": "ok",
		"item": map[string]interface{}{
			"id":                itemID,
			"name":              newName,
			"category":          curCat,
			"default_unit":      curUnit,
			"default_pack_size": curPack,
			"default_note":      curNote,
		},
		"aliases": loadAliases(app.db, ctx.HouseholdID),
	})
}

func (app *App) handleAliasByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	aliasID := strings.TrimPrefix(r.URL.Path, "/api/v1/aliases/")
	aliasID = strings.TrimSpace(strings.Split(aliasID, "/")[0])
	if aliasID == "" {
		writeErr(w, http.StatusBadRequest, "ID do alias inválido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	res, err := app.db.Exec(`DELETE FROM nfce_aliases WHERE id = ? AND household_id = ?`, aliasID, ctx.HouseholdID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao remover alias")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "Alias não encontrado nesta Casa")
		return
	}
	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "ALIAS_DELETED", fmt.Sprintf("alias=%s", aliasID))
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "deleted",
		"aliases": loadAliases(app.db, ctx.HouseholdID),
	})
}

func (app *App) handleListItems(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	var req struct {
		Name           string  `json:"name"`
		Category       string  `json:"category"`
		PlannedQty     float64 `json:"planned_qty"`
		Unit           string  `json:"unit"`
		PackSize       float64 `json:"pack_size"`
		Note           string  `json:"note"`
		AddSuggestions bool    `json:"add_suggestions"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	nowStr := nowBRT().Format(time.RFC3339)

	if req.AddSuggestions {
		cat, _, err := computeCatalogStats(app.db, ctx.HouseholdID, nowBRT())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao buscar sugestões")
			return
		}
		added := 0
		for _, c := range cat {
			if c.ReplenishStatus != "overdue" && c.ReplenishStatus != "soon" {
				continue
			}
			var cnt int
			_ = app.db.QueryRow(`SELECT COUNT(*) FROM shopping_list_items WHERE household_id = ? AND item_id = ?`, ctx.HouseholdID, c.ID).Scan(&cnt)
			if cnt > 0 {
				continue
			}
			_, err := app.db.Exec(
				`INSERT INTO shopping_list_items (id, household_id, item_id, planned_qty, unit, pack_size, note, added_by, created_at)
				 VALUES (?, ?, ?, 1, ?, ?, 'Sugestão automática de reposição', ?, ?)`,
				newID("li"), ctx.HouseholdID, c.ID, c.DefaultUnit, c.DefaultPackSize, ctx.DisplayName, nowStr,
			)
			if err == nil {
				added++
			}
		}
		if ctx.HouseholdID == DefaultHouseholdID {
			go app.pushHASensor()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "added": added})
		return
	}

	itemID, unit, pack, err := upsertCatalogItem(app.db, ctx.HouseholdID, req.Name, req.Category, req.Unit, req.PackSize)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	qty := req.PlannedQty
	if qty <= 0 {
		qty = 1
	}

	listID := newID("li")
	_, err = app.db.Exec(
		`INSERT INTO shopping_list_items (id, household_id, item_id, planned_qty, unit, pack_size, note, added_by, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		listID, ctx.HouseholdID, itemID, qty, unit, pack, strings.TrimSpace(req.Note), ctx.DisplayName, nowStr,
	)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao adicionar item na lista")
		return
	}

	if ctx.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}

	items, _ := loadActiveList(app.db, ctx.HouseholdID)
	var createdItem *ShoppingListItemView
	for i := range items {
		if items[i].ID == listID {
			createdItem = &items[i]
			break
		}
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"status": "ok",
		"id":     listID,
		"item":   createdItem,
	})
}

func (app *App) handleListItemByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/list/items/")
	id = strings.TrimSpace(strings.Split(id, "/")[0])
	if id == "" {
		writeErr(w, http.StatusBadRequest, "ID inválido")
		return
	}

	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	if r.Method == http.MethodDelete {
		res, err := app.db.Exec(`DELETE FROM shopping_list_items WHERE id = ? AND household_id = ?`, id, ctx.HouseholdID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao remover item")
			return
		}
		aff, _ := res.RowsAffected()
		if aff == 0 {
			writeErr(w, http.StatusNotFound, "Item não encontrado")
			return
		}
		if ctx.HouseholdID == DefaultHouseholdID {
			go app.pushHASensor()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "deleted"})
		return
	}

	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}

	var curItemID, curUnit, curNote, curStoreID, curCheckedAt string
	var curQty, curPack, curPrice float64
	var curChk int
	err := app.db.QueryRow(
		`SELECT item_id, planned_qty, unit, pack_size, note, checked, paid_unit_price, store_id, checked_at
		 FROM shopping_list_items WHERE id = ? AND household_id = ?`,
		id, ctx.HouseholdID,
	).Scan(&curItemID, &curQty, &curUnit, &curPack, &curNote, &curChk, &curPrice, &curStoreID, &curCheckedAt)
	if err != nil {
		writeErr(w, http.StatusNotFound, "Item não encontrado nesta Casa")
		return
	}

	var req struct {
		Checked        *bool    `json:"checked"`
		PaidUnitPrice  *float64 `json:"paid_unit_price"`
		PaidTotalPrice *float64 `json:"paid_total_price"`
		PlannedQty     *float64 `json:"planned_qty"`
		PackSize       *float64 `json:"pack_size"`
		Unit           *string  `json:"unit"`
		Note           *string  `json:"note"`
		StoreID        *string  `json:"store_id"`
		ItemID         *string  `json:"item_id"`
		Name           *string  `json:"name"`
		RenameCatalog  *bool    `json:"rename_catalog"`
		Category       *string  `json:"category"`
		AliasText      *string  `json:"alias_text"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	wasChecked := curChk == 1
	if req.PlannedQty != nil && *req.PlannedQty > 0 {
		curQty = *req.PlannedQty
	}
	if req.PackSize != nil && *req.PackSize > 0 {
		curPack = *req.PackSize
	}
	if req.Unit != nil && strings.TrimSpace(*req.Unit) != "" {
		curUnit = normalizeUnitLabel(*req.Unit)
	}
	if req.Note != nil {
		curNote = strings.TrimSpace(*req.Note)
	}
	if req.StoreID != nil {
		curStoreID = strings.TrimSpace(*req.StoreID)
	}
	if req.PaidUnitPrice != nil && *req.PaidUnitPrice >= 0 {
		curPrice = round2(*req.PaidUnitPrice)
	}
	if req.Checked != nil {
		if *req.Checked {
			curChk = 1
		} else {
			curChk = 0
		}
	}

	paidTotal := 0.0
	checkedAt := ""
	if curChk == 1 {
		if req.PaidTotalPrice != nil && *req.PaidTotalPrice >= 0 {
			paidTotal = round2(*req.PaidTotalPrice)
			if req.PaidUnitPrice == nil && curQty > 0 {
				curPrice = round2(paidTotal / curQty)
			}
		} else {
			paidTotal = round2(curQty * curPrice)
		}
		if wasChecked && strings.TrimSpace(curCheckedAt) != "" {
			checkedAt = curCheckedAt
		} else {
			checkedAt = nowBRT().Format(time.RFC3339)
		}
	}

	renameCatalog := true
	if req.RenameCatalog != nil {
		renameCatalog = *req.RenameCatalog
	}

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
		return
	}
	defer func() { _ = tx.Rollback() }()

	targetItemID, tErr := resolveEditedItemTarget(tx, ctx.HouseholdID, curItemID, req.ItemID, req.Name, req.Category, renameCatalog, curUnit, curPack)
	if tErr != nil {
		writeErr(w, http.StatusBadRequest, tErr.Error())
		return
	}

	if _, err := tx.Exec(
		`UPDATE shopping_list_items
		 SET item_id = ?, planned_qty = ?, unit = ?, pack_size = ?, note = ?, checked = ?, paid_unit_price = ?, paid_total_price = ?, store_id = ?, checked_at = ?
		 WHERE id = ? AND household_id = ?`,
		targetItemID, curQty, curUnit, curPack, curNote, curChk, curPrice, paidTotal, curStoreID, checkedAt, id, ctx.HouseholdID,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao atualizar item")
		return
	}
	if req.Note != nil && strings.TrimSpace(*req.Note) != "" {
		_, _ = tx.Exec(
			`UPDATE catalog_items SET default_unit = ?, default_pack_size = ?, default_note = ? WHERE id = ? AND household_id = ?`,
			curUnit, curPack, curNote, targetItemID, ctx.HouseholdID,
		)
	} else {
		_, _ = tx.Exec(
			`UPDATE catalog_items SET default_unit = ?, default_pack_size = ? WHERE id = ? AND household_id = ?`,
			curUnit, curPack, targetItemID, ctx.HouseholdID,
		)
	}
	if req.AliasText != nil && strings.TrimSpace(*req.AliasText) != "" {
		upsertAliasInExec(tx, ctx.HouseholdID, targetItemID, *req.AliasText, curNote)
	}

	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao salvar alterações do item")
		return
	}

	if req.ItemID != nil || req.Name != nil || req.PlannedQty != nil || req.PaidUnitPrice != nil || req.PaidTotalPrice != nil || req.Note != nil || req.AliasText != nil {
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "LIST_ITEM_EDITED", fmt.Sprintf("list=%s item=%s qty=%.2f %s", id, targetItemID, curQty, curUnit))
	}

	if ctx.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}

	items, _ := loadActiveList(app.db, ctx.HouseholdID)
	var updated *ShoppingListItemView
	for i := range items {
		if items[i].ID == id {
			updated = &items[i]
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"status": "ok", "item": updated})
}

func finishTripInTx(tx *sql.Tx, householdID, displayName, storeID, storeName string, purchaseTime time.Time) (string, int, float64, error) {
	rows, err := tx.Query(
		`SELECT id, item_id, planned_qty, unit, pack_size, note, paid_unit_price, paid_total_price
		 FROM shopping_list_items
		 WHERE household_id = ? AND checked = 1`,
		householdID,
	)
	if err != nil {
		return "", 0, 0, fmt.Errorf("erro ao ler carrinho: %w", err)
	}

	type checkedRow struct {
		listID    string
		itemID    string
		qty       float64
		unit      string
		packSize  float64
		note      string
		unitPrice float64
		totPrice  float64
	}
	var checked []checkedRow
	for rows.Next() {
		var cr checkedRow
		if err := rows.Scan(&cr.listID, &cr.itemID, &cr.qty, &cr.unit, &cr.packSize, &cr.note, &cr.unitPrice, &cr.totPrice); err == nil {
			if cr.totPrice <= 0 && cr.unitPrice > 0 {
				cr.totPrice = round2(cr.qty * cr.unitPrice)
			}
			checked = append(checked, cr)
		}
	}
	_ = rows.Close()

	if len(checked) == 0 {
		return "", 0, 0, fmt.Errorf("Marque pelo menos 1 item no carrinho antes de finalizar a compra.")
	}

	tripID := newID("trp")
	tsISO := purchaseTime.Format(time.RFC3339)
	wd := int(purchaseTime.Weekday())
	mo := int(purchaseTime.Month())
	totalSpent := 0.0
	for _, cr := range checked {
		totalSpent = round2(totalSpent + cr.totPrice)
	}

	if _, err := tx.Exec(
		`INSERT INTO purchase_trips (id, household_id, store_id, store_name, purchased_at, weekday, total_spent, items_count, buyer_name)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		tripID, householdID, storeID, storeName, tsISO, wd, totalSpent, len(checked), displayName,
	); err != nil {
		return "", 0, 0, fmt.Errorf("erro ao registrar compra: %w", err)
	}

	for _, cr := range checked {
		normPrice, normBase := computeNormalizedPrice(cr.unitPrice, cr.packSize, cr.unit)
		if _, err := tx.Exec(
			`INSERT INTO purchase_history
			 (id, household_id, trip_id, item_id, store_id, store_name, purchased_at, weekday, month, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, note, buyer_name)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newID("ph"), householdID, tripID, cr.itemID, storeID, storeName, tsISO, wd, mo,
			cr.qty, cr.unit, cr.packSize, cr.unitPrice, cr.totPrice, normPrice, normBase, cr.note, displayName,
		); err != nil {
			return "", 0, 0, fmt.Errorf("erro ao salvar histórico de itens: %w", err)
		}
		if strings.TrimSpace(cr.note) != "" {
			_, _ = tx.Exec(`UPDATE catalog_items SET default_note = ? WHERE id = ? AND household_id = ?`, cr.note, cr.itemID, householdID)
		}
		if _, err := tx.Exec(`DELETE FROM shopping_list_items WHERE id = ? AND household_id = ?`, cr.listID, householdID); err != nil {
			return "", 0, 0, fmt.Errorf("erro ao limpar carrinho: %w", err)
		}
	}

	return tripID, len(checked), totalSpent, nil
}

func (app *App) handleFinishTrip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	var req struct {
		StoreID     string `json:"store_id"`
		StoreName   string `json:"store_name"`
		PurchasedAt string `json:"purchased_at"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	purchaseTime := nowBRT()
	if strings.TrimSpace(req.PurchasedAt) != "" {
		if parsed, ok := parseTSBRT(req.PurchasedAt); ok {
			purchaseTime = parsed
		}
	}

	storeID := strings.TrimSpace(req.StoreID)
	storeName := strings.TrimSpace(req.StoreName)
	if storeID != "" {
		_ = app.db.QueryRow(`SELECT name FROM stores WHERE id = ? AND household_id = ?`, storeID, ctx.HouseholdID).Scan(&storeName)
	}
	if storeName == "" && storeID == "" {
		writeErr(w, http.StatusBadRequest, "Selecione ou informe o mercado da compra.")
		return
	}
	if storeID == "" || storeName == "" {
		if storeName == "" {
			storeName = storeID
		}
		err := app.db.QueryRow(`SELECT id, name FROM stores WHERE household_id = ? AND LOWER(name) = LOWER(?)`, ctx.HouseholdID, storeName).Scan(&storeID, &storeName)
		if err != nil {
			storeID = newID("st")
			_, _ = app.db.Exec(
				`INSERT INTO stores (id, household_id, name, created_at) VALUES (?, ?, ?, ?)`,
				storeID, ctx.HouseholdID, storeName, nowBRT().Format(time.RFC3339),
			)
		}
	}

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
		return
	}
	defer func() { _ = tx.Rollback() }()

	tripID, itemsCount, totalSpent, err := finishTripInTx(tx, ctx.HouseholdID, ctx.DisplayName, storeID, storeName, purchaseTime)
	if err != nil {
		if strings.HasPrefix(err.Error(), "Marque pelo menos") {
			writeErr(w, http.StatusBadRequest, err.Error())
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao confirmar compra")
		return
	}

	wd := int(purchaseTime.Weekday())
	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "TRIP_FINISHED", fmt.Sprintf("%s · %d itens · R$ %.2f (%s)", storeName, itemsCount, totalSpent, weekdayNamePT(wd)))
	if ctx.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":       "ok",
		"trip_id":      tripID,
		"store_name":   storeName,
		"weekday_name": weekdayNamePT(wd),
		"items_count":  itemsCount,
		"total_spent":  math.Round(totalSpent*100) / 100,
	})
}

func (app *App) handleTripByID(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/trips/"), "/")
	parts := strings.Split(trimmed, "/")
	tripID := ""
	if len(parts) > 0 {
		tripID = strings.TrimSpace(parts[0])
	}
	if tripID == "" || tripID == "finish" {
		writeErr(w, http.StatusBadRequest, "ID da compra inválido")
		return
	}

	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	if len(parts) == 3 && parts[1] == "items" && strings.TrimSpace(parts[2]) != "" {
		app.handleTripItemByID(w, r, ctx, tripID, strings.TrimSpace(parts[2]))
		return
	}

	var ts TripSummary
	var wd int
	err := app.db.QueryRow(
		`SELECT id, store_id, store_name, purchased_at, weekday, total_spent, items_count, buyer_name
		 FROM purchase_trips WHERE id = ? AND household_id = ?`,
		tripID, ctx.HouseholdID,
	).Scan(&ts.ID, &ts.StoreID, &ts.StoreName, &ts.PurchasedAt, &wd, &ts.TotalSpent, &ts.ItemsCount, &ts.BuyerName)
	if err != nil {
		writeErr(w, http.StatusNotFound, "Compra não encontrada nesta Casa")
		return
	}
	ts.WeekdayName = weekdayShortPT(wd)

	if r.Method == http.MethodGet {
		var accessKey string
		_ = app.db.QueryRow(
			`SELECT access_key FROM nfce_imports WHERE household_id = ? AND trip_id = ? ORDER BY created_at DESC LIMIT 1`,
			ctx.HouseholdID, tripID,
		).Scan(&accessKey)
		ts.NFCeValidated = strings.TrimSpace(accessKey) != ""

		rows, err := app.db.Query(
			`SELECT ph.id, ph.trip_id, ph.item_id, c.name, ph.store_id, ph.store_name, ph.purchased_at, ph.weekday,
			        ph.qty, ph.unit, ph.pack_size, ph.unit_price, ph.total_price, ph.normalized_price, ph.normalized_base, ph.note, ph.buyer_name
			 FROM purchase_history ph
			 JOIN catalog_items c ON c.id = ph.item_id AND c.household_id = ph.household_id
			 WHERE ph.household_id = ? AND ph.trip_id = ?
			 ORDER BY c.name ASC`,
			ctx.HouseholdID, tripID,
		)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao carregar itens da compra")
			return
		}
		defer rows.Close()

		var items []PurchaseHistoryRow
		for rows.Next() {
			var it PurchaseHistoryRow
			var iwd int
			if err := rows.Scan(
				&it.ID, &it.TripID, &it.ItemID, &it.ItemName, &it.StoreID, &it.StoreName, &it.PurchasedAt, &iwd,
				&it.Qty, &it.Unit, &it.PackSize, &it.UnitPrice, &it.TotalPrice, &it.NormalizedPrice, &it.NormalizedBase, &it.Note, &it.BuyerName,
			); err == nil {
				it.WeekdayName = weekdayShortPT(iwd)
				items = append(items, it)
			}
		}

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"trip":            ts,
			"nfce_access_key": accessKey,
			"items":           items,
		})
		return
	}

	if r.Method == http.MethodDelete {
		tx, err := app.db.Begin()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
			return
		}
		defer func() { _ = tx.Rollback() }()

		_, _ = tx.Exec(`DELETE FROM nfce_imports WHERE household_id = ? AND trip_id = ?`, ctx.HouseholdID, tripID)
		_, _ = tx.Exec(`DELETE FROM purchase_history WHERE household_id = ? AND trip_id = ?`, ctx.HouseholdID, tripID)
		if _, err := tx.Exec(`DELETE FROM purchase_trips WHERE id = ? AND household_id = ?`, tripID, ctx.HouseholdID); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao excluir compra")
			return
		}
		if err := tx.Commit(); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao confirmar exclusão da compra")
			return
		}

		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "TRIP_DELETED", fmt.Sprintf("%s · R$ %.2f (%d itens)", ts.StoreName, ts.TotalSpent, ts.ItemsCount))
		if ctx.HouseholdID == DefaultHouseholdID {
			go app.pushHASensor()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"status": "deleted"})
		return
	}

	writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
}

func (app *App) handleTripItemByID(w http.ResponseWriter, r *http.Request, ctx AuthContext, tripID, histID string) {
	var curItemID, curUnit, curNote string
	var curQty, curPack, curUnitPrice, curTotalPrice float64
	err := app.db.QueryRow(
		`SELECT item_id, qty, unit, pack_size, unit_price, total_price, note
		 FROM purchase_history WHERE id = ? AND trip_id = ? AND household_id = ?`,
		histID, tripID, ctx.HouseholdID,
	).Scan(&curItemID, &curQty, &curUnit, &curPack, &curUnitPrice, &curTotalPrice, &curNote)
	if err != nil {
		writeErr(w, http.StatusNotFound, "Item da compra não encontrado nesta Casa")
		return
	}

	if r.Method == http.MethodDelete {
		tx, err := app.db.Begin()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
			return
		}
		defer func() { _ = tx.Rollback() }()

		if _, err := tx.Exec(`DELETE FROM purchase_history WHERE id = ? AND trip_id = ? AND household_id = ?`, histID, tripID, ctx.HouseholdID); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao excluir item da compra")
			return
		}
		var newCount int
		var newTotal float64
		_ = tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(total_price), 0) FROM purchase_history WHERE household_id = ? AND trip_id = ?`, ctx.HouseholdID, tripID).Scan(&newCount, &newTotal)
		newTotal = round2(newTotal)
		tripDeleted := false
		if newCount == 0 {
			_, _ = tx.Exec(`DELETE FROM nfce_imports WHERE household_id = ? AND trip_id = ?`, ctx.HouseholdID, tripID)
			_, _ = tx.Exec(`DELETE FROM purchase_trips WHERE id = ? AND household_id = ?`, tripID, ctx.HouseholdID)
			tripDeleted = true
		} else {
			_, _ = tx.Exec(`UPDATE purchase_trips SET items_count = ?, total_spent = ? WHERE id = ? AND household_id = ?`, newCount, newTotal, tripID, ctx.HouseholdID)
		}
		if err := tx.Commit(); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao confirmar exclusão")
			return
		}
		writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "TRIP_ITEM_DELETED", fmt.Sprintf("trip=%s hist=%s trip_deleted=%v", tripID, histID, tripDeleted))
		if ctx.HouseholdID == DefaultHouseholdID {
			go app.pushHASensor()
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":           "deleted",
			"trip_deleted":     tripDeleted,
			"trip_items_count": newCount,
			"trip_total":       newTotal,
		})
		return
	}

	if r.Method != http.MethodPatch && r.Method != http.MethodPut {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}

	var req struct {
		ItemID        *string  `json:"item_id"`
		Name          *string  `json:"name"`
		RenameCatalog *bool    `json:"rename_catalog"`
		Category      *string  `json:"category"`
		Qty           *float64 `json:"qty"`
		Unit          *string  `json:"unit"`
		PackSize      *float64 `json:"pack_size"`
		UnitPrice     *float64 `json:"unit_price"`
		TotalPrice    *float64 `json:"total_price"`
		Note          *string  `json:"note"`
		AliasText     *string  `json:"alias_text"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	if req.Qty != nil && *req.Qty > 0 {
		curQty = *req.Qty
	}
	if req.Unit != nil && strings.TrimSpace(*req.Unit) != "" {
		curUnit = normalizeUnitLabel(*req.Unit)
	}
	if req.PackSize != nil && *req.PackSize > 0 {
		curPack = *req.PackSize
	}
	if req.Note != nil {
		curNote = strings.TrimSpace(*req.Note)
	}

	switch {
	case req.UnitPrice != nil && req.TotalPrice != nil:
		if *req.UnitPrice >= 0 {
			curUnitPrice = round2(*req.UnitPrice)
		}
		if *req.TotalPrice >= 0 {
			curTotalPrice = round2(*req.TotalPrice)
		}
	case req.TotalPrice != nil:
		if *req.TotalPrice >= 0 {
			curTotalPrice = round2(*req.TotalPrice)
			if curQty > 0 {
				curUnitPrice = round2(curTotalPrice / curQty)
			}
		}
	case req.UnitPrice != nil:
		if *req.UnitPrice >= 0 {
			curUnitPrice = round2(*req.UnitPrice)
			curTotalPrice = round2(curQty * curUnitPrice)
		}
	case req.Qty != nil:
		curTotalPrice = round2(curQty * curUnitPrice)
	}

	normPrice, normBase := computeNormalizedPrice(curUnitPrice, curPack, curUnit)
	renameCatalog := true
	if req.RenameCatalog != nil {
		renameCatalog = *req.RenameCatalog
	}

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
		return
	}
	defer func() { _ = tx.Rollback() }()

	targetItemID, tErr := resolveEditedItemTarget(tx, ctx.HouseholdID, curItemID, req.ItemID, req.Name, req.Category, renameCatalog, curUnit, curPack)
	if tErr != nil {
		writeErr(w, http.StatusBadRequest, tErr.Error())
		return
	}

	if _, err := tx.Exec(
		`UPDATE purchase_history
		 SET item_id = ?, qty = ?, unit = ?, pack_size = ?, unit_price = ?, total_price = ?, normalized_price = ?, normalized_base = ?, note = ?
		 WHERE id = ? AND trip_id = ? AND household_id = ?`,
		targetItemID, curQty, curUnit, curPack, curUnitPrice, curTotalPrice, normPrice, normBase, curNote,
		histID, tripID, ctx.HouseholdID,
	); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao atualizar item da compra")
		return
	}

	if req.Note != nil && strings.TrimSpace(*req.Note) != "" {
		_, _ = tx.Exec(`UPDATE catalog_items SET default_note = ?, default_unit = ?, default_pack_size = ? WHERE id = ? AND household_id = ?`, curNote, curUnit, curPack, targetItemID, ctx.HouseholdID)
	}
	if req.AliasText != nil && strings.TrimSpace(*req.AliasText) != "" {
		upsertAliasInExec(tx, ctx.HouseholdID, targetItemID, *req.AliasText, curNote)
	}

	var newCount int
	var newTotal float64
	_ = tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(total_price), 0) FROM purchase_history WHERE household_id = ? AND trip_id = ?`, ctx.HouseholdID, tripID).Scan(&newCount, &newTotal)
	newTotal = round2(newTotal)
	if _, err := tx.Exec(`UPDATE purchase_trips SET items_count = ?, total_spent = ? WHERE id = ? AND household_id = ?`, newCount, newTotal, tripID, ctx.HouseholdID); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao recalcular total da compra")
		return
	}

	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao confirmar edição do item")
		return
	}
	writeAuditLog(app.db, ctx.HouseholdID, ctx.DisplayName, "TRIP_ITEM_EDITED", fmt.Sprintf("trip=%s hist=%s item=%s qty=%.2f %s total=%.2f", tripID, histID, targetItemID, curQty, curUnit, curTotalPrice))
	if ctx.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":           "ok",
		"trip_id":          tripID,
		"history_id":       histID,
		"item_id":          targetItemID,
		"trip_items_count": newCount,
		"trip_total":       newTotal,
	})
}

func (app *App) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	res, err := computeMarketIntelligence(app.db, ctx.HouseholdID, nowBRT())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao calcular análises")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (app *App) handleItemHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctx, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/v1/items/")
	itemID := strings.TrimSpace(strings.TrimSuffix(path, "/history"))
	itemID = strings.TrimSuffix(itemID, "/")
	if itemID == "" {
		writeErr(w, http.StatusBadRequest, "ID do item inválido")
		return
	}

	_, catMap, _ := computeCatalogStats(app.db, ctx.HouseholdID, nowBRT())
	stat, hasItem := catMap[itemID]
	if !hasItem {
		writeErr(w, http.StatusNotFound, "Item não encontrado nesta Casa")
		return
	}

	rows, err := dbQueryItemHistory(app.db, ctx.HouseholdID, itemID, stat.Name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao buscar histórico")
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"item":    stat,
		"history": rows,
	})
}

func dbQueryItemHistory(db *sql.DB, householdID, itemID, itemName string) ([]PurchaseHistoryRow, error) {
	rows, err := db.Query(
		`SELECT id, trip_id, item_id, store_id, store_name, purchased_at, weekday, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, note, buyer_name
		 FROM purchase_history
		 WHERE household_id = ? AND item_id = ?
		 ORDER BY purchased_at ASC`,
		householdID, itemID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []PurchaseHistoryRow
	prevNorm := 0.0
	for rows.Next() {
		var r PurchaseHistoryRow
		var wd int
		if err := rows.Scan(
			&r.ID, &r.TripID, &r.ItemID, &r.StoreID, &r.StoreName, &r.PurchasedAt, &wd,
			&r.Qty, &r.Unit, &r.PackSize, &r.UnitPrice, &r.TotalPrice, &r.NormalizedPrice, &r.NormalizedBase, &r.Note, &r.BuyerName,
		); err == nil {
			r.ItemName = itemName
			r.WeekdayName = weekdayShortPT(wd)
			if prevNorm > 0 && r.NormalizedPrice > 0 {
				r.DiffVsPrevPct = round1(((r.NormalizedPrice - prevNorm) / prevNorm) * 100.0)
			}
			prevNorm = r.NormalizedPrice
			list = append(list, r)
		}
	}
	return list, nil
}
