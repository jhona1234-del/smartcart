package main

import (
	"database/sql"
	"math"
	"sort"
	"strings"
	"time"
)

type CatalogItemView struct {
	ID                  string  `json:"id"`
	Name                string  `json:"name"`
	Category            string  `json:"category"`
	DefaultUnit         string  `json:"default_unit"`
	DefaultPackSize     float64 `json:"default_pack_size"`
	DefaultNote         string  `json:"default_note"`
	LastNote            string  `json:"last_note"`
	PurchaseCount       int     `json:"purchase_count"`
	LastPrice           float64 `json:"last_price"`
	LastUnit            string  `json:"last_unit"`
	LastPackSize        float64 `json:"last_pack_size"`
	LastNormalizedPrice float64 `json:"last_normalized_price"`
	LastNormalizedBase  string  `json:"last_normalized_base"`
	LastStoreName       string  `json:"last_store_name"`
	LastPurchasedAt     string  `json:"last_purchased_at"`
	DaysSinceLast       int     `json:"days_since_last"`
	BestPrice           float64 `json:"best_price"`
	BestRawPrice        float64 `json:"best_raw_price"`
	BestStoreName       string  `json:"best_store_name"`
	BestWeekdayName     string  `json:"best_weekday_name"`
	AvgDurationDays     int     `json:"avg_duration_days"`
	NextDueInDays       int     `json:"next_due_in_days"`
	ReplenishStatus     string  `json:"replenish_status"`
	AnnualTrips         float64 `json:"annual_trips"`
	AnnualQty           float64 `json:"annual_qty"`
	AnnualCostBRL       float64 `json:"annual_cost_brl"`
}

type WeekdayStat struct {
	Weekday    int     `json:"weekday"`
	Name       string  `json:"name"`
	Short      string  `json:"short"`
	AvgDiffPct float64 `json:"avg_diff_pct"`
	Samples    int     `json:"samples"`
	TripsCount int     `json:"trips_count"`
	TotalSpent float64 `json:"total_spent"`
}

type StoreStat struct {
	StoreID         string  `json:"store_id"`
	StoreName       string  `json:"store_name"`
	TripsCount      int     `json:"trips_count"`
	TotalSpent      float64 `json:"total_spent"`
	LowestPriceWins int     `json:"lowest_price_wins"`
	AvgDiffPct      float64 `json:"avg_diff_pct"`
	Samples         int     `json:"samples"`
}

type TripSummary struct {
	ID            string  `json:"id"`
	StoreID       string  `json:"store_id"`
	StoreName     string  `json:"store_name"`
	PurchasedAt   string  `json:"purchased_at"`
	WeekdayName   string  `json:"weekday_name"`
	TotalSpent    float64 `json:"total_spent"`
	ItemsCount    int     `json:"items_count"`
	BuyerName     string  `json:"buyer_name"`
	NFCeValidated bool    `json:"nfce_validated"`
}

type PurchaseHistoryRow struct {
	ID              string  `json:"id"`
	TripID          string  `json:"trip_id"`
	ItemID          string  `json:"item_id"`
	ItemName        string  `json:"item_name"`
	StoreID         string  `json:"store_id"`
	StoreName       string  `json:"store_name"`
	PurchasedAt     string  `json:"purchased_at"`
	WeekdayName     string  `json:"weekday_name"`
	Qty             float64 `json:"qty"`
	Unit            string  `json:"unit"`
	PackSize        float64 `json:"pack_size"`
	UnitPrice       float64 `json:"unit_price"`
	TotalPrice      float64 `json:"total_price"`
	NormalizedPrice float64 `json:"normalized_price"`
	NormalizedBase  string  `json:"normalized_base"`
	Note            string  `json:"note"`
	BuyerName       string  `json:"buyer_name"`
	DiffVsPrevPct   float64 `json:"diff_vs_prev_pct"`
}

type AnalyticsResponse struct {
	MonthSpendBRL     float64           `json:"month_spend_brl"`
	Last30dSpendBRL   float64           `json:"last_30d_spend_brl"`
	AnnualForecastBRL float64           `json:"annual_forecast_brl"`
	TotalTrips        int               `json:"total_trips"`
	BestWeekday       string            `json:"best_weekday"`
	BestStore         string            `json:"best_store"`
	Weekdays          []WeekdayStat     `json:"weekdays"`
	Stores            []StoreStat       `json:"stores"`
	CatalogForecast   []CatalogItemView `json:"catalog_forecast"`
	RecentTrips       []TripSummary     `json:"recent_trips"`
}

func round2(v float64) float64 {
	return math.Round(v*100.0) / 100.0
}

func round1(v float64) float64 {
	return math.Round(v*10.0) / 10.0
}

func weekdayNamePT(w int) string {
	names := []string{"Domingo", "Segunda", "Terça", "Quarta", "Quinta", "Sexta", "Sábado"}
	if w < 0 || w > 6 {
		return ""
	}
	return names[w]
}

func weekdayShortPT(w int) string {
	names := []string{"Dom", "Seg", "Ter", "Qua", "Qui", "Sex", "Sáb"}
	if w < 0 || w > 6 {
		return ""
	}
	return names[w]
}

func normalizeUnitLabel(unit string) string {
	u := strings.ToLower(strings.TrimSpace(unit))
	switch u {
	case "g", "gr", "gramas":
		return "g"
	case "kg", "quilo", "quilos":
		return "kg"
	case "ml":
		return "ml"
	case "l", "lt", "litro", "litros":
		return "L"
	case "pct", "pacote", "pacotes":
		return "pct"
	default:
		return "un"
	}
}

// computeNormalizedPrice converte g->kg e ml->L para detectar reduflação (ex: 500g vs 400g).
func computeNormalizedPrice(unitPrice, packSize float64, unit string) (float64, string) {
	if packSize <= 0 {
		packSize = 1
	}
	if unitPrice < 0 {
		unitPrice = 0
	}
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "g", "gr", "gramas":
		kg := packSize / 1000.0
		if kg <= 0 {
			kg = 1
		}
		return round2(unitPrice / kg), "kg"
	case "kg", "quilo", "quilos":
		return round2(unitPrice / packSize), "kg"
	case "ml":
		liters := packSize / 1000.0
		if liters <= 0 {
			liters = 1
		}
		return round2(unitPrice / liters), "L"
	case "l", "lt", "litro", "litros":
		return round2(unitPrice / packSize), "L"
	default:
		return round2(unitPrice / packSize), "un"
	}
}

func brtMidnight(t time.Time) time.Time {
	tl := t.In(BRTLocation)
	return time.Date(tl.Year(), tl.Month(), tl.Day(), 0, 0, 0, 0, BRTLocation)
}

func parseTSBRT(raw string) (time.Time, bool) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, strings.TrimSpace(raw)); err == nil {
			if layout == "2006-01-02" {
				return time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, BRTLocation), true
			}
			return t.In(BRTLocation), true
		}
	}
	return time.Time{}, false
}

type histRec struct {
	itemID          string
	storeID         string
	storeName       string
	purchasedAt     string
	purchasedTime   time.Time
	weekday         int
	qty             float64
	unit            string
	packSize        float64
	unitPrice       float64
	totalPrice      float64
	normalizedPrice float64
	normalizedBase  string
	note            string
}

func computeCatalogStats(db *sql.DB, householdID string, now time.Time) ([]CatalogItemView, map[string]CatalogItemView, error) {
	rows, err := db.Query(
		`SELECT id, name, category, default_unit, default_pack_size, default_note FROM catalog_items WHERE household_id = ? ORDER BY name ASC`,
		householdID,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var catalog []CatalogItemView
	idxByID := make(map[string]int)
	for rows.Next() {
		var it CatalogItemView
		if err := rows.Scan(&it.ID, &it.Name, &it.Category, &it.DefaultUnit, &it.DefaultPackSize, &it.DefaultNote); err == nil {
			it.ReplenishStatus = "never"
			it.LastNote = it.DefaultNote
			idxByID[it.ID] = len(catalog)
			catalog = append(catalog, it)
		}
	}

	hRows, err := db.Query(
		`SELECT item_id, store_id, store_name, purchased_at, weekday, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, note
		 FROM purchase_history
		 WHERE household_id = ?
		 ORDER BY purchased_at ASC`,
		householdID,
	)
	if err != nil {
		return nil, nil, err
	}
	defer hRows.Close()

	grouped := make(map[string][]histRec)
	for hRows.Next() {
		var r histRec
		if err := hRows.Scan(
			&r.itemID, &r.storeID, &r.storeName, &r.purchasedAt, &r.weekday,
			&r.qty, &r.unit, &r.packSize, &r.unitPrice, &r.totalPrice, &r.normalizedPrice, &r.normalizedBase, &r.note,
		); err == nil {
			if t, ok := parseTSBRT(r.purchasedAt); ok {
				r.purchasedTime = t
			}
			grouped[r.itemID] = append(grouped[r.itemID], r)
		}
	}

	todayMid := brtMidnight(now)
	viewMap := make(map[string]CatalogItemView, len(catalog))

	for i := range catalog {
		it := &catalog[i]
		recs := grouped[it.ID]
		if len(recs) > 0 {
			it.PurchaseCount = len(recs)
			last := recs[len(recs)-1]
			it.LastPrice = round2(last.unitPrice)
			it.LastUnit = last.unit
			it.LastPackSize = last.packSize
			it.LastNormalizedPrice = round2(last.normalizedPrice)
			it.LastNormalizedBase = last.normalizedBase
			it.LastStoreName = last.storeName
			it.LastPurchasedAt = last.purchasedAt
			if strings.TrimSpace(last.note) != "" {
				it.LastNote = last.note
			} else {
				it.LastNote = it.DefaultNote
			}

			if !last.purchasedTime.IsZero() {
				days := int(todayMid.Sub(brtMidnight(last.purchasedTime)).Hours() / 24.0)
				if days < 0 {
					days = 0
				}
				it.DaysSinceLast = days
			}

			best := recs[0]
			var sumQty, sumCost float64
			var dayMids []time.Time
			for _, rec := range recs {
				sumQty += rec.qty
				sumCost += rec.totalPrice
				if rec.normalizedPrice > 0 && (best.normalizedPrice <= 0 || rec.normalizedPrice < best.normalizedPrice) {
					best = rec
				}
				if !rec.purchasedTime.IsZero() {
					mid := brtMidnight(rec.purchasedTime)
					if len(dayMids) == 0 || !dayMids[len(dayMids)-1].Equal(mid) {
						dayMids = append(dayMids, mid)
					}
				}
			}
			it.BestPrice = round2(best.normalizedPrice)
			it.BestRawPrice = round2(best.unitPrice)
			it.BestStoreName = best.storeName
			it.BestWeekdayName = weekdayShortPT(best.weekday)

			if len(dayMids) >= 2 {
				var gaps []int
				for j := 1; j < len(dayMids); j++ {
					gap := int(math.Round(dayMids[j].Sub(dayMids[j-1]).Hours() / 24.0))
					if gap >= 1 {
						gaps = append(gaps, gap)
					}
				}
				if len(gaps) > 0 {
					sort.Ints(gaps)
					if len(gaps)%2 == 1 {
						it.AvgDurationDays = gaps[len(gaps)/2]
					} else {
						it.AvgDurationDays = int(math.Round(float64(gaps[len(gaps)/2-1]+gaps[len(gaps)/2]) / 2.0))
					}
				}
			}

			if it.AvgDurationDays > 0 {
				it.NextDueInDays = it.AvgDurationDays - it.DaysSinceLast
				ratio := float64(it.DaysSinceLast) / float64(it.AvgDurationDays)
				if it.NextDueInDays <= 0 {
					it.ReplenishStatus = "overdue"
				} else if it.NextDueInDays <= 3 || ratio >= 0.80 {
					it.ReplenishStatus = "soon"
				} else {
					it.ReplenishStatus = "ok"
				}

				tripsPerYear := 365.0 / float64(it.AvgDurationDays)
				avgQty := sumQty / float64(len(recs))
				avgCost := sumCost / float64(len(recs))
				it.AnnualTrips = round1(tripsPerYear)
				it.AnnualQty = round1(tripsPerYear * avgQty)
				it.AnnualCostBRL = round2(tripsPerYear * avgCost)
			} else {
				it.ReplenishStatus = "learning"
			}
		}
		viewMap[it.ID] = *it
	}

	return catalog, viewMap, nil
}

func computeMarketIntelligence(db *sql.DB, householdID string, now time.Time) (AnalyticsResponse, error) {
	catalog, _, err := computeCatalogStats(db, householdID, now)
	if err != nil {
		return AnalyticsResponse{}, err
	}

	resp := AnalyticsResponse{
		CatalogForecast: catalog,
	}

	for _, it := range catalog {
		resp.AnnualForecastBRL = round2(resp.AnnualForecastBRL + it.AnnualCostBRL)
	}

	// Trips stats
	wdTrips := make(map[int]int)
	wdSpent := make(map[int]float64)
	type storeAgg struct {
		id, name   string
		trips      int
		spent      float64
		wins       int
		diffSum    float64
		diffCount  int
	}
	storeMap := make(map[string]*storeAgg)
	getStore := func(id, name string) *storeAgg {
		key := id
		if key == "" {
			key = strings.ToLower(strings.TrimSpace(name))
		}
		if ag, ok := storeMap[key]; ok {
			return ag
		}
		ag := &storeAgg{id: id, name: name}
		storeMap[key] = ag
		return ag
	}

	nowBRTVal := now.In(BRTLocation)
	curYear, curMonth, _ := nowBRTVal.Date()
	cutoff30d := nowBRTVal.AddDate(0, 0, -30)

	validatedTripIDs := make(map[string]bool)
	vRows, err := db.Query(`SELECT DISTINCT trip_id FROM nfce_imports WHERE household_id = ? AND trip_id != ''`, householdID)
	if err == nil {
		defer vRows.Close()
		for vRows.Next() {
			var tid string
			if err := vRows.Scan(&tid); err == nil && tid != "" {
				validatedTripIDs[tid] = true
			}
		}
	}

	tRows, err := db.Query(
		`SELECT id, store_id, store_name, purchased_at, weekday, total_spent, items_count, buyer_name
		 FROM purchase_trips
		 WHERE household_id = ?
		 ORDER BY purchased_at DESC`,
		householdID,
	)
	if err == nil {
		defer tRows.Close()
		for tRows.Next() {
			var ts TripSummary
			var wd int
			if err := tRows.Scan(&ts.ID, &ts.StoreID, &ts.StoreName, &ts.PurchasedAt, &wd, &ts.TotalSpent, &ts.ItemsCount, &ts.BuyerName); err == nil {
				ts.WeekdayName = weekdayShortPT(wd)
				ts.NFCeValidated = validatedTripIDs[ts.ID]
				resp.TotalTrips++
				if len(resp.RecentTrips) < 20 {
					resp.RecentTrips = append(resp.RecentTrips, ts)
				}
				wdTrips[wd]++
				wdSpent[wd] += ts.TotalSpent
				ag := getStore(ts.StoreID, ts.StoreName)
				ag.trips++
				ag.spent += ts.TotalSpent

				if dt, ok := parseTSBRT(ts.PurchasedAt); ok {
					y, m, _ := dt.Date()
					if y == curYear && m == curMonth {
						resp.MonthSpendBRL = round2(resp.MonthSpendBRL + ts.TotalSpent)
					}
					if !dt.Before(cutoff30d) {
						resp.Last30dSpendBRL = round2(resp.Last30dSpendBRL + ts.TotalSpent)
					}
				}
			}
		}
	}

	// Purchase history for price comparison across weekdays & stores
	hRows, err := db.Query(
		`SELECT item_id, store_id, store_name, weekday, normalized_price
		 FROM purchase_history
		 WHERE household_id = ? AND normalized_price > 0`,
		householdID,
	)
	if err == nil {
		defer hRows.Close()
		type sample struct {
			itemID, storeID, storeName string
			weekday                    int
			norm                       float64
		}
		var all []sample
		itemSum := make(map[string]float64)
		itemCnt := make(map[string]int)
		bestByItem := make(map[string]sample)

		for hRows.Next() {
			var s sample
			if err := hRows.Scan(&s.itemID, &s.storeID, &s.storeName, &s.weekday, &s.norm); err == nil {
				all = append(all, s)
				itemSum[s.itemID] += s.norm
				itemCnt[s.itemID]++
				prev, ok := bestByItem[s.itemID]
				if !ok || s.norm < prev.norm {
					bestByItem[s.itemID] = s
				}
			}
		}

		for _, best := range bestByItem {
			if itemCnt[best.itemID] >= 2 {
				getStore(best.storeID, best.storeName).wins++
			}
		}

		wdDiffSum := make(map[int]float64)
		wdSamples := make(map[int]int)
		for _, s := range all {
			if itemCnt[s.itemID] < 2 {
				continue
			}
			mean := itemSum[s.itemID] / float64(itemCnt[s.itemID])
			if mean <= 0 {
				continue
			}
			diffPct := ((s.norm - mean) / mean) * 100.0
			wdDiffSum[s.weekday] += diffPct
			wdSamples[s.weekday]++

			ag := getStore(s.storeID, s.storeName)
			ag.diffSum += diffPct
			ag.diffCount++
		}

		for wd := 0; wd < 7; wd++ {
			avg := 0.0
			if wdSamples[wd] > 0 {
				avg = round1(wdDiffSum[wd] / float64(wdSamples[wd]))
			}
			resp.Weekdays = append(resp.Weekdays, WeekdayStat{
				Weekday:    wd,
				Name:       weekdayNamePT(wd),
				Short:      weekdayShortPT(wd),
				AvgDiffPct: avg,
				Samples:    wdSamples[wd],
				TripsCount: wdTrips[wd],
				TotalSpent: round2(wdSpent[wd]),
			})
		}
	}

	bestWD := ""
	bestWDPct := 1e9
	for _, w := range resp.Weekdays {
		if w.Samples > 0 && w.AvgDiffPct < bestWDPct {
			bestWDPct = w.AvgDiffPct
			bestWD = w.Name
		}
	}
	resp.BestWeekday = bestWD

	for _, ag := range storeMap {
		avg := 0.0
		if ag.diffCount > 0 {
			avg = round1(ag.diffSum / float64(ag.diffCount))
		}
		resp.Stores = append(resp.Stores, StoreStat{
			StoreID:         ag.id,
			StoreName:       ag.name,
			TripsCount:      ag.trips,
			TotalSpent:      round2(ag.spent),
			LowestPriceWins: ag.wins,
			AvgDiffPct:      avg,
			Samples:         ag.diffCount,
		})
	}
	sort.Slice(resp.Stores, func(i, j int) bool {
		if resp.Stores[i].Samples != resp.Stores[j].Samples && (resp.Stores[i].Samples == 0 || resp.Stores[j].Samples == 0) {
			return resp.Stores[i].Samples > resp.Stores[j].Samples
		}
		if resp.Stores[i].AvgDiffPct != resp.Stores[j].AvgDiffPct {
			return resp.Stores[i].AvgDiffPct < resp.Stores[j].AvgDiffPct
		}
		return resp.Stores[i].TripsCount > resp.Stores[j].TripsCount
	})
	if len(resp.Stores) > 0 && (resp.Stores[0].Samples > 0 || resp.Stores[0].TripsCount > 0) {
		resp.BestStore = resp.Stores[0].StoreName
	}

	return resp, nil
}
