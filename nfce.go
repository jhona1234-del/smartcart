package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/html"
)

var (
	ErrCaptchaRequired = errors.New("CAPTCHA_REQUIRED")

	reAccessKey    = regexp.MustCompile(`(?:\d[\s\-]?){44}`)
	reDigitsOnly   = regexp.MustCompile(`\D+`)
	reCNPJ         = regexp.MustCompile(`(?i)CNPJ[:\s]*(\d{2}\.?\d{3}\.?\d{3}/?\d{4}-?\d{2})`)
	reEmission     = regexp.MustCompile(`(?i)Emiss[ãa]o[:\s]*(\d{2}/\d{2}/\d{4}\s+\d{2}:\d{2}(?::\d{2})?)`)
	reDateOnlyBR   = regexp.MustCompile(`(\d{2}/\d{2}/\d{4})(?:\s+(\d{2}:\d{2}(?::\d{2})?))?`)
	reMoneyBR      = regexp.MustCompile(`(\d{1,3}(?:\.\d{3})*,\d{1,4}|\d+,\d{1,4}|\d+\.\d{2})`)
	reTotalPay     = regexp.MustCompile(`(?i)Valor\s+(?:a\s+pagar|total(?:\s+R\$)?)\s*R?\$?[:\s]*([\d.,]+)`)
	reEscapedTable = regexp.MustCompile(`(?s)<table[^>]*>.*?</table>`)
	rePlainLine    = regexp.MustCompile(`(?i)Qtde\.?:\s*([\d.,]+).*?UN:\s*([A-Za-z]+).*?Vl\.\s*Unit\.?:\s*([\d.,]+).*?(?:Vl\.\s*Total[:\s]*([\d.,]+))?`)
	rePackDims     = regexp.MustCompile(`(?i)\b(\d{1,3})\s*[xX×]\s*(\d{1,4})\s*(m|mt|mts|cm|g|gr|kg|ml|l|lt|un|folhas?)\b`)
	rePackSingle   = regexp.MustCompile(`(?i)\b(\d+(?:[.,]\d+)?)\s*(ml|l|lt|lts|kg|g|gr|m|mt|mts|cm|un|rolos?|lavagens?|doses?)\b`)
	reCodeDigits   = regexp.MustCompile(`(?i)(?:C[óo]d(?:igo)?\.?\s*:?\s*)?(\d{1,14})`)
	reUniEscape    = regexp.MustCompile(`\\u([0-9a-fA-F]{4})`)
	reSpaces       = regexp.MustCompile(`\s+`)
)

type NFCeRawItem struct {
	RawDesc       string  `json:"raw_desc"`
	RawCode       string  `json:"raw_code"`
	Qty           float64 `json:"qty"`
	Unit          string  `json:"unit"`
	UnitPrice     float64 `json:"unit_price"`
	TotalPrice    float64 `json:"total_price"`
	ExtractedNote string  `json:"extracted_note"`
}

type NFCeParsedReceipt struct {
	SourceURL string        `json:"source_url"`
	AccessKey string        `json:"access_key"`
	StoreName string        `json:"store_name"`
	StoreCNPJ string        `json:"store_cnpj"`
	IssuedAt  string        `json:"issued_at"`
	TotalBRL  float64       `json:"total_brl"`
	Items     []NFCeRawItem `json:"items"`
	Layout    string        `json:"layout"`
}

type NFCeReconciledItem struct {
	Index             int     `json:"index"`
	RawDesc           string  `json:"raw_desc"`
	RawDescNorm       string  `json:"raw_desc_norm"`
	RawCode           string  `json:"raw_code"`
	Qty               float64 `json:"qty"`
	Unit              string  `json:"unit"`
	UnitPrice         float64 `json:"unit_price"`
	TotalPrice        float64 `json:"total_price"`
	ExtractedNote     string  `json:"extracted_note"`
	MatchStatus       string  `json:"match_status"` // ok, diff, on_list_unchecked, new_in_nfce
	MatchMethod       string  `json:"match_method"` // alias, semantic, gemini, new
	MatchScore        float64 `json:"match_score"`
	MatchedItemID     string  `json:"matched_item_id"`
	MatchedItemName   string  `json:"matched_item_name"`
	MatchedListID     string  `json:"matched_list_id"`
	AppQty            float64 `json:"app_qty"`
	AppUnitPrice      float64 `json:"app_unit_price"`
	AppTotalPrice     float64 `json:"app_total_price"`
	AppNote           string  `json:"app_note"`
	SuggestedNewName  string  `json:"suggested_new_name"`
	SuggestedCategory string  `json:"suggested_category,omitempty"`
	GeminiCleaned     bool    `json:"gemini_cleaned,omitempty"`
}

type NFCeTripItemRef struct {
	HistoryID  string  `json:"history_id"`
	ItemID     string  `json:"item_id"`
	Name       string  `json:"name"`
	Qty        float64 `json:"qty"`
	Unit       string  `json:"unit"`
	PackSize   float64 `json:"pack_size"`
	UnitPrice  float64 `json:"unit_price"`
	TotalPrice float64 `json:"total_price"`
	Note       string  `json:"note"`
}

type NFCeTripCandidate struct {
	ID                string            `json:"id"`
	StoreID           string            `json:"store_id"`
	StoreName         string            `json:"store_name"`
	PurchasedAt       string            `json:"purchased_at"`
	WeekdayName       string            `json:"weekday_name"`
	TotalSpent        float64           `json:"total_spent"`
	ItemsCount        int               `json:"items_count"`
	BuyerName         string            `json:"buyer_name"`
	Score             float64           `json:"score"`
	MatchedItemsCount int               `json:"matched_items_count"`
	TotalDiffBRL      float64           `json:"total_diff_brl"`
	AlreadyValidated  bool              `json:"already_validated"`
	Items             []NFCeTripItemRef `json:"items"`
}

type NFCeMissingItem struct {
	ListID     string  `json:"list_id"`
	ItemID     string  `json:"item_id"`
	Name       string  `json:"name"`
	Qty        float64 `json:"qty"`
	Unit       string  `json:"unit"`
	UnitPrice  float64 `json:"unit_price"`
	TotalPrice float64 `json:"total_price"`
	Note       string  `json:"note"`
}

type NFCeStoreMatch struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	CNPJ          string `json:"cnpj"`
	LegalName     string `json:"legal_name"`
	SuggestedName string `json:"suggested_name"`
	MatchedBy     string `json:"matched_by"` // cnpj, name, new
}

type NFCeParseResponse struct {
	SourceURL       string               `json:"source_url"`
	AccessKey       string               `json:"access_key"`
	IssuedAt        string               `json:"issued_at"`
	Layout          string               `json:"layout"`
	AlreadyImported bool                 `json:"already_imported"`
	Store           NFCeStoreMatch       `json:"store"`
	Totals          map[string]float64   `json:"totals"`
	Items           []NFCeReconciledItem `json:"items"`
	MissingFromNFCe []NFCeMissingItem    `json:"missing_from_nfce"`
	RawItemsCount   int                  `json:"raw_items_count"`
	CandidateTrips  []NFCeTripCandidate  `json:"candidate_trips,omitempty"`
	SuggestedTripID string               `json:"suggested_trip_id,omitempty"`
	SuggestedMode   string               `json:"suggested_mode"`
	GeminiUsed      bool                 `json:"gemini_used"`
}

func validateNFCeURL(rawURL string, allowTestHosts bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("URL inválida: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("URL deve começar com http:// ou https://")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, fmt.Errorf("URL sem domínio válido")
	}

	if allowTestHosts {
		return u, nil
	}

	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return nil, fmt.Errorf("endereço interno bloqueado por segurança")
		}
		return nil, fmt.Errorf("URL deve apontar para portal oficial da SEFAZ (.gov.br)")
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") {
		return nil, fmt.Errorf("endereço local bloqueado por segurança")
	}

	allowed := strings.HasSuffix(host, ".gov.br") ||
		strings.Contains(host, "nfce") ||
		strings.Contains(host, "sefaz") ||
		strings.Contains(host, "svrs") ||
		strings.Contains(host, "fazenda")
	if !allowed {
		return nil, fmt.Errorf("domínio não reconhecido como portal de NFC-e/SEFAZ: %s", host)
	}
	return u, nil
}

func decodeToUTF8(data []byte, contentType string) string {
	ct := strings.ToLower(contentType)
	forceLatin1 := strings.Contains(ct, "iso-8859-1") || strings.Contains(ct, "latin1") || strings.Contains(ct, "windows-1252") || strings.Contains(ct, "cp1252")
	if !forceLatin1 && utf8.Valid(data) {
		return string(data)
	}
	// Windows-1252 / ISO-8859-1 fallback (common in legacy Brazilian SEFAZ portals)
	runes := make([]rune, len(data))
	for i, b := range data {
		switch b {
		case 0x80:
			runes[i] = '€'
		case 0x82:
			runes[i] = '‚'
		case 0x84:
			runes[i] = '„'
		case 0x85:
			runes[i] = '…'
		case 0x91:
			runes[i] = '‘'
		case 0x92:
			runes[i] = '’'
		case 0x93:
			runes[i] = '“'
		case 0x94:
			runes[i] = '”'
		case 0x96:
			runes[i] = '–'
		case 0x97:
			runes[i] = '—'
		default:
			runes[i] = rune(b)
		}
	}
	return string(runes)
}

func isCaptchaHTML(raw string) bool {
	low := strings.ToLower(raw)
	if strings.Contains(low, "g-recaptcha") ||
		strings.Contains(low, "h-captcha") ||
		strings.Contains(low, "cf-turnstile") ||
		strings.Contains(low, "recaptcha/api") ||
		strings.Contains(low, "não sou um robô") ||
		strings.Contains(low, "nao sou um robo") ||
		strings.Contains(low, "verify you are human") ||
		strings.Contains(low, "digite os caracteres da imagem") {
		return true
	}
	if strings.Contains(low, "captcha") && !strings.Contains(low, "tabresult") && !strings.Contains(low, "nfcdetalhe_item") {
		return true
	}
	return false
}

func unescapeJSHTML(s string) string {
	s = reUniEscape.ReplaceAllStringFunc(s, func(m string) string {
		if code, err := strconv.ParseInt(m[2:], 16, 32); err == nil {
			return string(rune(code))
		}
		return m
	})
	r := strings.NewReplacer(`\"`, `"`, `\'`, `'`, `\/`, `/`, `\r`, "", `\n`, "\n", `\t`, " ")
	return r.Replace(s)
}

func (app *App) fetchNFCeHTML(ctx context.Context, rawURL string) (string, string, error) {
	u, err := validateNFCeURL(rawURL, app.allowTestNFCeHosts)
	if err != nil {
		return "", "", err
	}

	jar, _ := cookiejar.New(nil)
	transport := http.DefaultTransport
	if app.httpClient != nil && app.httpClient.Transport != nil {
		transport = app.httpClient.Transport
	}
	client := &http.Client{
		Jar:       jar,
		Timeout:   20 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return fmt.Errorf("muitos redirecionamentos")
			}
			_, err := validateNFCeURL(req.URL.String(), app.allowTestNFCeHosts)
			return err
		},
	}

	currentURL := u
	for hop := 0; hop <= 2; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return "", "", err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36")
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "pt-BR,pt;q=0.9,en;q=0.7")

		resp, err := client.Do(req)
		if err != nil {
			return "", "", fmt.Errorf("erro ao consultar SEFAZ: %w", err)
		}
		bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return "", "", fmt.Errorf("erro ao ler resposta da SEFAZ: %w", readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", "", fmt.Errorf("portal da SEFAZ retornou HTTP %d", resp.StatusCode)
		}

		bodyStr := decodeToUTF8(bodyBytes, resp.Header.Get("Content-Type"))
		if isCaptchaHTML(bodyStr) {
			return "", resp.Request.URL.String(), ErrCaptchaRequired
		}

		// If page already contains receipt tables, return immediately
		low := strings.ToLower(bodyStr)
		if strings.Contains(low, "tabresult") || strings.Contains(low, "nfcdetalhe_item") || strings.Contains(low, "txttit") || strings.Contains(low, "danfenfce") {
			return bodyStr, resp.Request.URL.String(), nil
		}

		// Check for embedded iframe (common in SEFAZ-RS NFCE-COM.aspx wrappers)
		if hop < 2 {
			if iframeSrc := findNFCeIframeSrc(bodyStr); iframeSrc != "" {
				nextU, err := resp.Request.URL.Parse(iframeSrc)
				if err == nil {
					if _, vErr := validateNFCeURL(nextU.String(), app.allowTestNFCeHosts); vErr == nil {
						currentURL = nextU
						continue
					}
				}
			}
		}
		return bodyStr, resp.Request.URL.String(), nil
	}
	return "", currentURL.String(), fmt.Errorf("não foi possível carregar o conteúdo da nota após seguir iframes")
}

func findNFCeIframeSrc(htmlStr string) string {
	doc, err := html.Parse(strings.NewReader(htmlStr))
	if err != nil {
		return ""
	}
	var found string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if found != "" {
			return
		}
		if n.Type == html.ElementNode && strings.EqualFold(n.Data, "iframe") {
			src := strings.TrimSpace(getAttr(n, "src"))
			low := strings.ToLower(src)
			if src != "" && (strings.Contains(low, "consultapublica") || strings.Contains(low, "dfe") || strings.Contains(low, "nfce") || strings.Contains(low, "danfe")) {
				found = src
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return found
}

func getAttr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, cls string) bool {
	if n.Type != html.ElementNode {
		return false
	}
	c := getAttr(n, "class")
	if c == "" {
		return false
	}
	for _, part := range strings.Fields(c) {
		if strings.EqualFold(part, cls) {
			return true
		}
	}
	return false
}

func nodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(cur *html.Node) {
		if cur.Type == html.TextNode {
			b.WriteString(cur.Data)
			b.WriteByte(' ')
		}
		for c := cur.FirstChild; c != nil; c = c.NextSibling {
			if c.Type == html.ElementNode && (strings.EqualFold(c.Data, "script") || strings.EqualFold(c.Data, "style")) {
				continue
			}
			walk(c)
		}
	}
	walk(n)
	return strings.TrimSpace(reSpaces.ReplaceAllString(b.String(), " "))
}

func findFirst(root *html.Node, match func(*html.Node) bool) *html.Node {
	if root == nil {
		return nil
	}
	if match(root) {
		return root
	}
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		if hit := findFirst(c, match); hit != nil {
			return hit
		}
	}
	return nil
}

func findAll(root *html.Node, match func(*html.Node) bool) []*html.Node {
	var out []*html.Node
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n == nil {
			return
		}
		if match(n) {
			out = append(out, n)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return out
}

func parseBRNumber(s string) float64 {
	m := reMoneyBR.FindString(strings.TrimSpace(s))
	if m == "" {
		// try plain integer
		clean := strings.TrimSpace(s)
		reInt := regexp.MustCompile(`\d+`)
		im := reInt.FindString(clean)
		if im == "" {
			return 0
		}
		v, _ := strconv.ParseFloat(im, 64)
		return v
	}
	if strings.Contains(m, ",") {
		m = strings.ReplaceAll(m, ".", "")
		m = strings.ReplaceAll(m, ",", ".")
	}
	v, _ := strconv.ParseFloat(m, 64)
	return v
}

func extractAccessKey(sourceURL, text string) string {
	if sourceURL != "" {
		if u, err := url.Parse(sourceURL); err == nil {
			for _, key := range []string{"p", "chNFe", "chave", "chnfe"} {
				v := strings.TrimSpace(u.Query().Get(key))
				if v != "" {
					head := strings.Split(v, "|")[0]
					digits := reDigitsOnly.ReplaceAllString(head, "")
					if len(digits) >= 44 {
						return digits[:44]
					}
				}
			}
		}
	}
	if m := reAccessKey.FindString(text); m != "" {
		d := reDigitsOnly.ReplaceAllString(m, "")
		if len(d) == 44 {
			return d
		}
	}
	return ""
}

func parseIssuedAtBR(text string) string {
	rawDate := ""
	if m := reEmission.FindStringSubmatch(text); len(m) >= 2 {
		rawDate = m[1]
	} else if m := reDateOnlyBR.FindStringSubmatch(text); len(m) >= 2 {
		rawDate = strings.TrimSpace(m[1] + " " + m[2])
	}
	if rawDate == "" {
		return ""
	}
	for _, layout := range []string{"02/01/2006 15:04:05", "02/01/2006 15:04", "02/01/2006"} {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(rawDate), BRTLocation); err == nil {
			if layout == "02/01/2006" {
				t = time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, BRTLocation)
			}
			return t.Format(time.RFC3339)
		}
	}
	return ""
}

func parseNFCeUnit(raw string) string {
	clean := strings.ToUpper(strings.TrimSpace(raw))
	clean = strings.TrimPrefix(clean, "UN:")
	clean = strings.TrimPrefix(clean, "UNID:")
	clean = strings.TrimSpace(clean)
	fields := strings.Fields(clean)
	if len(fields) > 0 {
		clean = fields[0]
	}
	switch clean {
	case "KG", "KILO", "QUILO":
		return "kg"
	case "G", "GR", "GRAMA":
		return "g"
	case "L", "LT", "LTS", "LITRO":
		return "L"
	case "ML":
		return "ml"
	case "PCT", "PC", "PACOTE", "FD", "FARDO":
		return "pct"
	default:
		return "un"
	}
}

func extractReceiptNote(rawDesc string) string {
	up := strings.ToUpper(rawDesc)
	var parts []string

	// Multi-pack / roll dimensions first (e.g. 16X20M, 12X30M)
	if m := rePackDims.FindStringSubmatch(up); len(m) == 4 {
		u := strings.ToLower(m[3])
		switch u {
		case "mt", "mts":
			u = "m"
		case "gr":
			u = "g"
		case "lt":
			u = "L"
		}
		parts = append(parts, m[1]+"x"+m[2]+u)
	}

	// Characteristic keywords
	type kwSpec struct {
		re    *regexp.Regexp
		label string
	}
	kws := []kwSpec{
		{regexp.MustCompile(`\bCONC(?:ENTRADO|ENT)?\b`), "Concentrado"},
		{regexp.MustCompile(`\bSEM\s+LACTOSE\b|\bZERO\s+LACTOSE\b`), "Zero lactose"},
		{regexp.MustCompile(`\bDESNATADO\b|\bDESN\b`), "Desnatado"},
		{regexp.MustCompile(`\bSEMI\s*DESN\w*\b`), "Semidesnatado"},
		{regexp.MustCompile(`\bINTEGRAL\b|\bINT\b`), "Integral"},
		{regexp.MustCompile(`\bEXTRA\s*VIRGEM\b`), "Extra virgem"},
		{regexp.MustCompile(`\bFOLHA\s*DUPLA\b|\bFD\b`), "Folha dupla"},
		{regexp.MustCompile(`\bZERO\b`), "Zero"},
		{regexp.MustCompile(`\bLIGHT\b`), "Light"},
		{regexp.MustCompile(`\bDIET\b`), "Diet"},
		{regexp.MustCompile(`\bREFIL\b`), "Refil"},
	}
	for _, kw := range kws {
		if kw.re.MatchString(up) {
			parts = append(parts, kw.label)
		}
	}

	// Single size if not already captured by dimensions
	if !strings.Contains(strings.Join(parts, " "), "x") {
		if m := rePackSingle.FindStringSubmatch(up); len(m) == 3 {
			num := strings.ReplaceAll(m[1], ".", ",")
			u := strings.ToLower(m[2])
			switch u {
			case "lt", "lts", "l":
				u = "L"
			case "gr":
				u = "g"
			case "mt", "mts":
				u = "m"
			}
			parts = append(parts, num+u)
		}
	}

	// Deduplicate preserving order
	seen := make(map[string]bool)
	var final []string
	for _, p := range parts {
		k := strings.ToLower(p)
		if !seen[k] {
			seen[k] = true
			final = append(final, p)
		}
	}
	if len(final) > 4 {
		final = final[:4]
	}
	return strings.Join(final, " · ")
}

func parseNFCeHTML(htmlStr, sourceURL string) (NFCeParsedReceipt, error) {
	rec := NFCeParsedReceipt{SourceURL: sourceURL}

	// Unescape inline JS HTML when SEFAZ wraps #tabResult inside a script tag
	workingHTML := htmlStr
	low := strings.ToLower(htmlStr)
	if !strings.Contains(low, `id="tabresult"`) && !strings.Contains(low, `id='tabresult'`) && (strings.Contains(low, `\"tabresult\"`) || strings.Contains(low, "danfenfce")) {
		unescaped := unescapeJSHTML(htmlStr)
		if m := reEscapedTable.FindString(unescaped); m != "" {
			workingHTML = m + "\n" + unescaped
		} else {
			workingHTML = unescaped
		}
	}

	doc, err := html.Parse(strings.NewReader(workingHTML))
	if err != nil {
		return rec, fmt.Errorf("erro ao interpretar HTML da nota: %w", err)
	}

	// Metadata from full text
	fullText := nodeText(doc)
	rec.AccessKey = extractAccessKey(sourceURL, fullText)
	if m := reCNPJ.FindStringSubmatch(fullText); len(m) >= 2 {
		rec.StoreCNPJ = reDigitsOnly.ReplaceAllString(m[1], "")
	}
	rec.IssuedAt = parseIssuedAtBR(fullText)

	// Store name
	for _, matcher := range []func(*html.Node) bool{
		func(n *html.Node) bool {
			return n.Type == html.ElementNode && strings.EqualFold(getAttr(n, "id"), "u20")
		},
		func(n *html.Node) bool { return hasClass(n, "txtTopo") },
		func(n *html.Node) bool { return hasClass(n, "NFCCabecalho_SubTitulo") },
	} {
		if el := findFirst(doc, matcher); el != nil {
			txt := strings.TrimSpace(nodeText(el))
			if txt != "" && !strings.Contains(strings.ToUpper(txt), "CNPJ") {
				rec.StoreName = txt
				break
			}
		}
	}

	// Layout 1: SVRS / RS / Modern SEFAZ (#tabResult / .txtTit / .txtTit2)
	var rows []*html.Node
	if tab := findFirst(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && strings.EqualFold(getAttr(n, "id"), "tabResult")
	}); tab != nil {
		rows = findAll(tab, func(n *html.Node) bool {
			return n.Type == html.ElementNode && strings.EqualFold(n.Data, "tr")
		})
	} else {
		rows = findAll(doc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && strings.EqualFold(n.Data, "tr") &&
				findFirst(n, func(c *html.Node) bool { return hasClass(c, "txtTit") || hasClass(c, "txtTit2") }) != nil
		})
	}

	for _, tr := range rows {
		titEl := findFirst(tr, func(c *html.Node) bool { return hasClass(c, "txtTit") || hasClass(c, "txtTit2") })
		if titEl == nil {
			continue
		}
		rawDesc := strings.TrimSpace(nodeText(titEl))
		if rawDesc == "" {
			continue
		}
		rawCode := ""
		if codEl := findFirst(tr, func(c *html.Node) bool { return hasClass(c, "RCod") }); codEl != nil {
			if m := reCodeDigits.FindStringSubmatch(nodeText(codEl)); len(m) >= 2 {
				rawCode = m[1]
			}
		}
		qty := 1.0
		if qEl := findFirst(tr, func(c *html.Node) bool { return hasClass(c, "Rqtd") }); qEl != nil {
			if v := parseBRNumber(nodeText(qEl)); v > 0 {
				qty = v
			}
		}
		unitRaw := "UN"
		if uEl := findFirst(tr, func(c *html.Node) bool { return hasClass(c, "RUN") }); uEl != nil {
			unitRaw = nodeText(uEl)
		}
		unitPrice := 0.0
		if pEl := findFirst(tr, func(c *html.Node) bool { return hasClass(c, "RvlUnit") }); pEl != nil {
			unitPrice = parseBRNumber(nodeText(pEl))
		}
		totalPrice := 0.0
		if vEl := findFirst(tr, func(c *html.Node) bool { return hasClass(c, "valor") }); vEl != nil {
			totalPrice = parseBRNumber(nodeText(vEl))
		}
		if totalPrice <= 0 && unitPrice > 0 {
			totalPrice = round2(qty * unitPrice)
		}
		if unitPrice <= 0 && totalPrice > 0 && qty > 0 {
			unitPrice = round2(totalPrice / qty)
		}
		rec.Items = append(rec.Items, NFCeRawItem{
			RawDesc:       rawDesc,
			RawCode:       rawCode,
			Qty:           round2(qty),
			Unit:          parseNFCeUnit(unitRaw),
			UnitPrice:     round2(unitPrice),
			TotalPrice:    round2(totalPrice),
			ExtractedNote: extractReceiptNote(rawDesc),
		})
	}
	if len(rec.Items) > 0 {
		rec.Layout = "svrs_tabresult"
	}

	// Layout 2: Classic SEFAZ-RS NFCDetalhe_Item (6 columns: Código | Descrição | Qtde | Un | Vl.Unit | Vl.Total)
	if len(rec.Items) == 0 {
		allTR := findAll(doc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && strings.EqualFold(n.Data, "tr")
		})
		for _, tr := range allTR {
			tds := findAll(tr, func(c *html.Node) bool {
				return c.Type == html.ElementNode && strings.EqualFold(c.Data, "td") && hasClass(c, "NFCDetalhe_Item")
			})
			if len(tds) < 6 {
				continue
			}
			rawCode := strings.TrimSpace(nodeText(tds[0]))
			rawDesc := strings.TrimSpace(nodeText(tds[1]))
			if rawDesc == "" || strings.EqualFold(rawDesc, "descrição") || strings.EqualFold(rawDesc, "descricao") {
				continue
			}
			qty := parseBRNumber(nodeText(tds[2]))
			if qty <= 0 {
				qty = 1
			}
			unitRaw := nodeText(tds[3])
			unitPrice := parseBRNumber(nodeText(tds[4]))
			totalPrice := parseBRNumber(nodeText(tds[5]))
			if totalPrice <= 0 && unitPrice > 0 {
				totalPrice = round2(qty * unitPrice)
			}
			rec.Items = append(rec.Items, NFCeRawItem{
				RawDesc:       rawDesc,
				RawCode:       rawCode,
				Qty:           round2(qty),
				Unit:          parseNFCeUnit(unitRaw),
				UnitPrice:     round2(unitPrice),
				TotalPrice:    round2(totalPrice),
				ExtractedNote: extractReceiptNote(rawDesc),
			})
		}
		if len(rec.Items) > 0 {
			rec.Layout = "sefaz_rs_classic"
		}
	}

	// Total extraction
	if totBlock := findFirst(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && strings.EqualFold(getAttr(n, "id"), "totalNota")
	}); totBlock != nil {
		if maxEl := findFirst(totBlock, func(c *html.Node) bool {
			return hasClass(c, "totalNumb") && hasClass(c, "txtMax")
		}); maxEl != nil {
			rec.TotalBRL = round2(parseBRNumber(nodeText(maxEl)))
		}
	}
	if rec.TotalBRL <= 0 {
		if m := reTotalPay.FindStringSubmatch(fullText); len(m) >= 2 {
			rec.TotalBRL = round2(parseBRNumber(m[1]))
		}
	}
	if rec.TotalBRL <= 0 {
		sum := 0.0
		for _, it := range rec.Items {
			sum = round2(sum + it.TotalPrice)
		}
		rec.TotalBRL = sum
	}

	if len(rec.Items) == 0 {
		return rec, fmt.Errorf("nenhum item encontrado no HTML da nota (layout não reconhecido)")
	}
	return rec, nil
}

func parseNFCePlainText(rawText string) (NFCeParsedReceipt, error) {
	rec := NFCeParsedReceipt{Layout: "plain_text"}
	rec.AccessKey = extractAccessKey("", rawText)
	if m := reCNPJ.FindStringSubmatch(rawText); len(m) >= 2 {
		rec.StoreCNPJ = reDigitsOnly.ReplaceAllString(m[1], "")
	}
	rec.IssuedAt = parseIssuedAtBR(rawText)

	rawLines := strings.Split(rawText, "\n")
	var lines []string
	for _, ln := range rawLines {
		t := strings.TrimSpace(reSpaces.ReplaceAllString(ln, " "))
		if t != "" {
			lines = append(lines, t)
		}
	}

	// Heuristic store name: first meaningful line before CNPJ / NFC-e header
	for _, ln := range lines {
		up := strings.ToUpper(ln)
		if strings.Contains(up, "CNPJ") || strings.Contains(up, "DOCUMENTO AUXILIAR") || strings.Contains(up, "DANFE") || strings.Contains(up, "QTDE") {
			continue
		}
		if len(ln) >= 3 && !rePlainLine.MatchString(ln) {
			rec.StoreName = ln
			break
		}
	}

	for i, ln := range lines {
		m := rePlainLine.FindStringSubmatch(ln)
		if len(m) < 4 {
			continue
		}
		qty := parseBRNumber(m[1])
		if qty <= 0 {
			qty = 1
		}
		unit := parseNFCeUnit(m[2])
		unitPrice := parseBRNumber(m[3])
		totPrice := 0.0
		if len(m) >= 5 && m[4] != "" {
			totPrice = parseBRNumber(m[4])
		}
		if totPrice <= 0 && unitPrice > 0 {
			totPrice = round2(qty * unitPrice)
		}

		// Find product title on previous line (ignoring standalone "(Código: ...)" lines)
		rawDesc := ""
		rawCode := ""
		for j := i - 1; j >= 0 && j >= i-3; j-- {
			prev := lines[j]
			up := strings.ToUpper(prev)
			if strings.HasPrefix(up, "(CÓD") || strings.HasPrefix(up, "(COD") || strings.HasPrefix(up, "CÓD") || strings.HasPrefix(up, "COD:") {
				if cm := reCodeDigits.FindStringSubmatch(prev); len(cm) >= 2 {
					rawCode = cm[1]
				}
				continue
			}
			if rePlainLine.MatchString(prev) {
				break
			}
			// Strip trailing "(Código: 1234)" if inline
			if idx := strings.Index(strings.ToUpper(prev), "(C"); idx > 0 {
				if cm := reCodeDigits.FindStringSubmatch(prev[idx:]); len(cm) >= 2 {
					rawCode = cm[1]
				}
				prev = strings.TrimSpace(prev[:idx])
			}
			rawDesc = prev
			break
		}
		if rawDesc == "" {
			continue
		}
		rec.Items = append(rec.Items, NFCeRawItem{
			RawDesc:       rawDesc,
			RawCode:       rawCode,
			Qty:           round2(qty),
			Unit:          unit,
			UnitPrice:     round2(unitPrice),
			TotalPrice:    round2(totPrice),
			ExtractedNote: extractReceiptNote(rawDesc),
		})
	}

	if m := reTotalPay.FindStringSubmatch(rawText); len(m) >= 2 {
		rec.TotalBRL = round2(parseBRNumber(m[1]))
	}
	if rec.TotalBRL <= 0 {
		sum := 0.0
		for _, it := range rec.Items {
			sum = round2(sum + it.TotalPrice)
		}
		rec.TotalBRL = sum
	}
	if len(rec.Items) == 0 {
		return rec, fmt.Errorf("não foi possível identificar itens no texto colado (esperado formato Qtde.: / UN: / Vl. Unit.:)")
	}
	return rec, nil
}

// --- Semantic normalization & PT-BR supermarket matching ---

func normPT(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch r {
		case 'á', 'à', 'â', 'ã', 'ä':
			r = 'a'
		case 'é', 'è', 'ê', 'ë':
			r = 'e'
		case 'í', 'ì', 'î', 'ï':
			r = 'i'
		case 'ó', 'ò', 'ô', 'õ', 'ö':
			r = 'o'
		case 'ú', 'ù', 'û', 'ü':
			r = 'u'
		case 'ç':
			r = 'c'
		case 'ñ':
			r = 'n'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsSpace(r) {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(reSpaces.ReplaceAllString(b.String(), " "))
}

var ptStopwords = map[string]bool{
	"de": true, "da": true, "do": true, "das": true, "dos": true,
	"com": true, "sem": true, "para": true, "por": true, "e": true,
	"a": true, "o": true, "un": true, "und": true, "pc": true, "pct": true,
	"cx": true, "fd": true, "pt": true, "tp": true, "sc": true, "gf": true,
	"lt": true, "kg": true, "gr": true, "ml": true, "l": true, "g": true,
	"c": true, "x": true, "tipo": true,
}

var ptAbbrevMap = map[string]string{
	"amac": "amaciante", "amaci": "amaciante",
	"pap": "papel", "hig": "higienico", "higi": "higienico",
	"det": "detergente", "deterg": "detergente",
	"sab": "sabao", "desinf": "desinfetante", "san": "sanitaria",
	"ag": "agua", "cr": "creme", "dent": "dental",
	"shamp": "shampoo", "cond": "condicionador", "desod": "desodorante",
	"bisc": "biscoito", "bol": "bolacha",
	"refrig": "refrigerante", "refr": "refrigerante",
	"marg": "margarina", "mant": "manteiga",
	"iog": "iogurte", "qjo": "queijo", "queij": "queijo",
	"muss": "queijo", "mucarela": "queijo", "mussarela": "queijo",
	"pres": "presunto", "mac": "macarrao", "espag": "macarrao", "penne": "macarrao",
	"tom": "tomate", "tomat": "tomate", "ext": "extrato",
	"ol": "oleo", "acuc": "acucar", "far": "farinha", "trig": "trigo",
	"feij": "feijao", "arr": "arroz", "caf": "cafe",
	"leit": "leite", "uht": "leite",
	"frang": "frango", "sassami": "frango",
	"carn": "carne", "patinho": "carne", "alcatra": "carne", "coxao": "carne", "acem": "carne", "moida": "carne",
	"ling": "linguica", "batat": "batata", "cebol": "cebola",
	"banan": "banana", "laranj": "laranja", "choc": "chocolate",
	"cerv": "cerveja", "ovo": "ovos", "azeit": "azeite",
	"petisc": "racao", "conc": "concentrado", "concent": "concentrado",
	"int": "integral", "desn": "desnatado",
	"liq": "liquido", "emb": "embalagem", "toalh": "toalha",
	"alvej": "alvejante", "esponj": "esponja", "esc": "escova",
	"sals": "salsicha", "mort": "mortadela", "calab": "calabresa",
	"req": "requeijao", "ferm": "fermento", "achoc": "achocolatado",
	"polp": "polpa", "suc": "suco", "vin": "vinagre", "temp": "tempero",
	"salg": "salgadinho", "p": "pao",
}

var ptBrandHints = map[string][]string{
	"downy": {"amaciante"}, "comfort": {"amaciante"}, "ype": {"detergente", "amaciante", "sabao"},
	"neve": {"papel", "higienico"}, "personal": {"papel", "higienico"}, "dualette": {"papel", "higienico"},
	"elege": {"leite"}, "tirol": {"leite"}, "piracanjuba": {"leite"}, "italac": {"leite"}, "ninho": {"leite"},
	"omo": {"sabao"}, "ariel": {"sabao"}, "tixan": {"sabao"}, "brilhante": {"sabao"},
	"coca": {"refrigerante"}, "guarana": {"refrigerante"}, "pepsi": {"refrigerante"}, "fanta": {"refrigerante"},
	"melitta": {"cafe"}, "pilao": {"cafe"}, "caboclo": {"cafe"},
	"heinz": {"molho", "tomate"}, "fugini": {"molho", "tomate"}, "quero": {"molho", "tomate"},
	"colgate": {"creme", "dental"}, "sorriso": {"creme", "dental"},
	"lacta": {"chocolate"}, "garoto": {"chocolate"}, "nestle": {"chocolate"},
	"qualy": {"margarina"}, "doriana": {"margarina"},
	"sadia": {"frango"}, "perdigao": {"frango"},
}

func expandTokens(raw string) []string {
	norm := normPT(raw)
	words := strings.Fields(norm)
	seen := make(map[string]bool)
	var out []string
	add := func(t string) {
		if t == "" || ptStopwords[t] {
			return
		}
		// Skip pure numbers or size tokens like 500ml, 12x30m
		if rePackDims.MatchString(t) || rePackSingle.MatchString(t) {
			return
		}
		allDigits := true
		for _, r := range t {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			return
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}

	for i, w := range words {
		// Skip modifier phrase "ao leite" / "sabor X" / "de leite" when preceded by a real head noun (e.g. "CHOC LACTA AO LEITE" -> chocolate, NOT leite)
		if i > 0 && w == "ao" {
			continue
		}
		if i >= 2 && (words[i-1] == "ao" || words[i-1] == "sabor") {
			continue
		}
		if w == "p" && i+1 < len(words) && strings.HasPrefix(words[i+1], "hig") {
			add("papel")
			continue
		}
		if w == "p" && i+1 < len(words) && strings.HasPrefix(words[i+1], "forma") {
			add("pao")
			continue
		}
		if mapped, ok := ptAbbrevMap[w]; ok {
			add(mapped)
		} else {
			add(w)
		}
		if hints, ok := ptBrandHints[w]; ok {
			for _, h := range hints {
				add(h)
			}
		}
	}
	return out
}

func bigramDice(a, b string) float64 {
	if a == b {
		return 1.0
	}
	if len(a) < 2 || len(b) < 2 {
		return 0
	}
	bgA := make(map[string]int)
	for i := 0; i < len(a)-1; i++ {
		bgA[a[i:i+2]]++
	}
	inter := 0
	for i := 0; i < len(b)-1; i++ {
		g := b[i : i+2]
		if bgA[g] > 0 {
			bgA[g]--
			inter++
		}
	}
	return (2.0 * float64(inter)) / float64((len(a)-1)+(len(b)-1))
}

func semanticScore(rawTokens, candTokens []string) float64 {
	if len(rawTokens) == 0 || len(candTokens) == 0 {
		return 0
	}
	matchedSum := 0.0
	for _, ct := range candTokens {
		best := 0.0
		for _, rt := range rawTokens {
			if rt == ct {
				best = 1.0
				break
			}
			if len(rt) >= 4 && len(ct) >= 4 && (strings.HasPrefix(rt, ct) || strings.HasPrefix(ct, rt)) {
				if 0.85 > best {
					best = 0.85
				}
			}
			d := bigramDice(rt, ct)
			if d >= 0.72 && d > best {
				best = d * 0.9
			}
		}
		matchedSum += best
	}
	candCoverage := matchedSum / float64(len(candTokens))

	rawHit := 0.0
	for _, rt := range rawTokens {
		for _, ct := range candTokens {
			if rt == ct || (len(rt) >= 4 && len(ct) >= 4 && (strings.HasPrefix(rt, ct) || strings.HasPrefix(ct, rt))) {
				rawHit += 1.0
				break
			}
		}
	}
	rawCoverage := rawHit / float64(len(rawTokens))
	score := candCoverage*0.78 + rawCoverage*0.22
	// Head-noun alignment bonus/penalty in PT-BR product titles (first meaningful token is usually the product category)
	if rawTokens[0] == candTokens[0] {
		score += 0.10
	} else {
		// Penalize weak partial matches where the receipt's primary product noun doesn't match the candidate at all
		headMatched := false
		for _, ct := range candTokens {
			if rawTokens[0] == ct || (len(rawTokens[0]) >= 4 && len(ct) >= 4 && (strings.HasPrefix(rawTokens[0], ct) || strings.HasPrefix(ct, rawTokens[0]))) {
				headMatched = true
				break
			}
		}
		if !headMatched && len(candTokens) == 1 {
			score -= 0.25
		}
	}
	if score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return round2(score)
}

func cleanSuggestedName(raw string) string {
	s := strings.TrimSpace(rePackDims.ReplaceAllString(raw, ""))
	s = strings.TrimSpace(reSpaces.ReplaceAllString(s, " "))
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		if m, ok := ptAbbrevMap[w]; ok && (w == "amac" || w == "pap" || w == "hig" || w == "det" || w == "desinf" || w == "qjo" || w == "refrig" || w == "choc") {
			w = m
		}
		r := []rune(w)
		if len(r) > 0 && (i == 0 || len(r) > 2) {
			r[0] = unicode.ToUpper(r[0])
		}
		words[i] = string(r)
	}
	res := strings.Join(words, " ")
	if len(res) > 48 {
		res = strings.TrimSpace(res[:48])
	}
	return res
}

func titleCaseStoreName(raw string) string {
	clean := strings.TrimSpace(reSpaces.ReplaceAllString(raw, " "))
	if clean == "" {
		return "Mercado"
	}
	words := strings.Fields(strings.ToLower(clean))
	skip := map[string]bool{"de": true, "da": true, "do": true, "das": true, "dos": true, "e": true, "s/a": true, "ltda": true}
	for i, w := range words {
		if skip[w] && i > 0 {
			continue
		}
		r := []rune(w)
		if len(r) > 0 {
			r[0] = unicode.ToUpper(r[0])
		}
		words[i] = string(r)
	}
	return strings.Join(words, " ")
}

func matchStore(stores []Store, receiptName, receiptCNPJ string) NFCeStoreMatch {
	cnpjDigits := reDigitsOnly.ReplaceAllString(receiptCNPJ, "")
	if cnpjDigits != "" {
		for _, s := range stores {
			if reDigitsOnly.ReplaceAllString(s.CNPJ, "") == cnpjDigits && s.CNPJ != "" {
				return NFCeStoreMatch{
					ID:            s.ID,
					Name:          s.Name,
					CNPJ:          cnpjDigits,
					LegalName:     receiptName,
					SuggestedName: s.Name,
					MatchedBy:     "cnpj",
				}
			}
		}
	}

	normRec := normPT(receiptName)
	if normRec != "" {
		for _, s := range stores {
			ns := normPT(s.Name)
			nl := normPT(s.LegalName)
			if (len(ns) >= 4 && strings.Contains(normRec, ns)) ||
				(len(nl) >= 4 && (strings.Contains(normRec, nl) || strings.Contains(nl, normRec))) {
				return NFCeStoreMatch{
					ID:            s.ID,
					Name:          s.Name,
					CNPJ:          cnpjDigits,
					LegalName:     receiptName,
					SuggestedName: s.Name,
					MatchedBy:     "name",
				}
			}
		}
	}

	sug := titleCaseStoreName(receiptName)
	return NFCeStoreMatch{
		CNPJ:          cnpjDigits,
		LegalName:     receiptName,
		SuggestedName: sug,
		MatchedBy:     "new",
	}
}

type geminiItemEnhancement struct {
	ItemID    string `json:"item_id"`
	CleanName string `json:"clean_name"`
	Category  string `json:"category"`
	Note      string `json:"note"`
}

var defaultGeminiModels = []string{"gemini-3.1-flash-lite", "gemini-3-flash-preview", "gemini-flash-lite-latest", "gemini-2.5-flash"}

func (app *App) geminiEndpointBase() string {
	b := strings.TrimRight(strings.TrimSpace(app.geminiBaseURL), "/")
	if b == "" {
		return "https://generativelanguage.googleapis.com"
	}
	return b
}

func (app *App) callGeminiJSON(ctx context.Context, apiKey string, models []string, reqBody map[string]interface{}, timeout time.Duration) (string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return "", fmt.Errorf("chave Gemini vazia")
	}
	rawBody, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}
	var lastErr error
	for _, model := range models {
		cCtx, cancel := context.WithTimeout(ctx, timeout)
		endpoint := app.geminiEndpointBase() + "/v1beta/models/" + url.PathEscape(model) + ":generateContent?key=" + url.QueryEscape(apiKey)
		req, err := http.NewRequestWithContext(cCtx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{Timeout: timeout}
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			log.Printf("SmartCart Gemini (%s) falhou: erro de rede", model)
			continue
		}
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
		_ = resp.Body.Close()
		cancel()

		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("gemini %s HTTP %d", model, resp.StatusCode)
			log.Printf("SmartCart Gemini (%s) retornou HTTP %d", model, resp.StatusCode)
			continue
		}
		var gResp struct {
			Candidates []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"candidates"`
		}
		if err := json.Unmarshal(bodyBytes, &gResp); err != nil {
			lastErr = err
			continue
		}
		if len(gResp.Candidates) == 0 || len(gResp.Candidates[0].Content.Parts) == 0 {
			lastErr = fmt.Errorf("gemini %s resposta vazia", model)
			continue
		}
		txt := strings.TrimSpace(gResp.Candidates[0].Content.Parts[0].Text)
		if txt == "" {
			lastErr = fmt.Errorf("gemini %s texto vazio", model)
			continue
		}
		return txt, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("nenhum modelo Gemini disponível")
	}
	return "", lastErr
}

func (app *App) geminiSemanticBoost(ctx context.Context, apiKey string, unmatched []NFCeReconciledItem, catalog []CatalogItemView) (map[int]geminiItemEnhancement, bool) {
	if strings.TrimSpace(apiKey) == "" || len(unmatched) == 0 {
		return nil, false
	}
	type catRef struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var refs []catRef
	validIDs := make(map[string]bool)
	for _, c := range catalog {
		if len(refs) >= 120 {
			break
		}
		refs = append(refs, catRef{ID: c.ID, Name: c.Name})
		validIDs[c.ID] = true
	}
	type rItem struct {
		Index int    `json:"index"`
		Desc  string `json:"desc"`
	}
	var reqItems []rItem
	for _, u := range unmatched {
		reqItems = append(reqItems, rItem{Index: u.Index, Desc: u.RawDesc})
	}
	payloadPrompt := map[string]interface{}{
		"task":    "Você é um especialista em cupons fiscais (NFC-e) de supermercados brasileiros. Para cada item abreviado da nota: (1) se existir item equivalente em 'catalog', retorne seu item_id (senão null); (2) retorne clean_name com nome limpo e legível em PT-BR (ex: 'PAP HIG NEVE FD 12X30M' -> 'Papel Higiênico Neve'); (3) retorne category entre: Laticínios, Hortifrúti, Açougue, Padaria, Mercearia, Bebidas, Limpeza, Higiene, Congelados, Pet, Geral; (4) retorne note com detalhes úteis opcionais (marca, peso/volume, concentrado, etc).",
		"catalog": refs,
		"items":   reqItems,
		"output":  "Responda APENAS JSON válido no formato {\"items\":[{\"index\":0,\"item_id\":null,\"clean_name\":\"Nome limpo\",\"category\":\"Mercearia\",\"note\":\"500g\"}]}",
	}
	promptBytes, _ := json.Marshal(payloadPrompt)

	reqBody := map[string]interface{}{
		"contents": []map[string]interface{}{
			{"parts": []map[string]string{{"text": string(promptBytes)}}},
		},
		"generationConfig": map[string]interface{}{
			"responseMimeType": "application/json",
			"temperature":      0.0,
		},
	}

	txt, err := app.callGeminiJSON(ctx, apiKey, defaultGeminiModels, reqBody, 12*time.Second)
	if err != nil {
		return nil, false
	}

	var parsed struct {
		Items []struct {
			Index     int    `json:"index"`
			ItemID    string `json:"item_id"`
			CleanName string `json:"clean_name"`
			Category  string `json:"category"`
			Note      string `json:"note"`
		} `json:"items"`
		Matches []struct {
			Index  int    `json:"index"`
			ItemID string `json:"item_id"`
		} `json:"matches"`
	}
	if err := json.Unmarshal([]byte(txt), &parsed); err != nil {
		return nil, false
	}

	out := make(map[int]geminiItemEnhancement)
	for _, it := range parsed.Items {
		enh := geminiItemEnhancement{
			CleanName: strings.TrimSpace(it.CleanName),
			Category:  strings.TrimSpace(it.Category),
			Note:      strings.TrimSpace(it.Note),
		}
		if it.ItemID != "" && validIDs[it.ItemID] {
			enh.ItemID = it.ItemID
		}
		out[it.Index] = enh
	}
	// Back-compat if a mock or model responds with legacy {"matches":[...]}
	if len(out) == 0 && len(parsed.Matches) > 0 {
		for _, m := range parsed.Matches {
			if m.ItemID != "" && validIDs[m.ItemID] {
				out[m.Index] = geminiItemEnhancement{ItemID: m.ItemID}
			}
		}
	}
	return out, len(out) > 0
}

func (app *App) parseNFCeWithGeminiImage(ctx context.Context, apiKey, imgBase64, mimeType string) (NFCeParsedReceipt, error) {
	var rec NFCeParsedReceipt
	if strings.TrimSpace(apiKey) == "" {
		return rec, fmt.Errorf("chave da API Gemini não configurada para esta Casa")
	}
	cleanB64 := strings.TrimSpace(imgBase64)
	if idx := strings.Index(cleanB64, ","); idx >= 0 && strings.HasPrefix(strings.ToLower(cleanB64[:idx]), "data:") {
		header := cleanB64[:idx]
		cleanB64 = strings.TrimSpace(cleanB64[idx+1:])
		if mimeType == "" {
			header = strings.TrimPrefix(strings.ToLower(header), "data:")
			if semi := strings.Index(header, ";"); semi > 0 {
				mimeType = strings.TrimSpace(header[:semi])
			}
		}
	}
	if cleanB64 == "" {
		return rec, fmt.Errorf("imagem da nota vazia")
	}
	mimeType = strings.TrimSpace(mimeType)
	if mimeType == "" {
		mimeType = "image/jpeg"
	}

	prompt := "Extraia todos os dados desta foto de cupom fiscal brasileiro (NFC-e / SAT). Responda APENAS JSON válido no formato exato: {\"store_name\":\"...\",\"store_cnpj\":\"apenas digitos\",\"issued_at\":\"DD/MM/YYYY HH:MM\",\"total_brl\":0.0,\"items\":[{\"raw_desc\":\"descricao do cupom\",\"qty\":1.0,\"unit\":\"UN|KG|L|PCT\",\"unit_price\":0.0,\"total_price\":0.0}]}. Use ponto decimal nos números."
	reqBody := map[string]interface{}{
		"contents": []map[string]interface{}{
			{
				"parts": []map[string]interface{}{
					{"text": prompt},
					{"inlineData": map[string]string{
						"mimeType": mimeType,
						"data":     cleanB64,
					}},
				},
			},
		},
		"generationConfig": map[string]interface{}{
			"responseMimeType": "application/json",
			"temperature":      0.0,
		},
	}

	txt, err := app.callGeminiJSON(ctx, apiKey, defaultGeminiModels, reqBody, 25*time.Second)
	if err != nil {
		return rec, fmt.Errorf("erro ao ler foto da nota com Gemini IA: %w", err)
	}

	var parsed struct {
		StoreName string  `json:"store_name"`
		StoreCNPJ string  `json:"store_cnpj"`
		IssuedAt  string  `json:"issued_at"`
		TotalBRL  float64 `json:"total_brl"`
		Items     []struct {
			RawDesc    string  `json:"raw_desc"`
			Qty        float64 `json:"qty"`
			Unit       string  `json:"unit"`
			UnitPrice  float64 `json:"unit_price"`
			TotalPrice float64 `json:"total_price"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(txt), &parsed); err != nil {
		return rec, fmt.Errorf("resposta da IA em formato inesperado: %w", err)
	}

	rec.Layout = "gemini_vision"
	rec.StoreName = strings.TrimSpace(parsed.StoreName)
	rec.StoreCNPJ = reDigitsOnly.ReplaceAllString(parsed.StoreCNPJ, "")
	if parsed.IssuedAt != "" {
		rec.IssuedAt = parseIssuedAtBR(parsed.IssuedAt)
		if rec.IssuedAt == "" {
			if dt, ok := parseTSBRT(parsed.IssuedAt); ok {
				rec.IssuedAt = dt.Format(time.RFC3339)
			}
		}
	}
	rec.TotalBRL = round2(parsed.TotalBRL)

	for _, it := range parsed.Items {
		desc := strings.TrimSpace(it.RawDesc)
		if desc == "" {
			continue
		}
		qty := it.Qty
		if qty <= 0 {
			qty = 1
		}
		unitPrice := round2(it.UnitPrice)
		totPrice := round2(it.TotalPrice)
		if totPrice <= 0 && unitPrice > 0 {
			totPrice = round2(qty * unitPrice)
		}
		if unitPrice <= 0 && totPrice > 0 && qty > 0 {
			unitPrice = round2(totPrice / qty)
		}
		rec.Items = append(rec.Items, NFCeRawItem{
			RawDesc:       desc,
			Qty:           round2(qty),
			Unit:          parseNFCeUnit(it.Unit),
			UnitPrice:     unitPrice,
			TotalPrice:    totPrice,
			ExtractedNote: extractReceiptNote(desc),
		})
	}

	if rec.TotalBRL <= 0 {
		sum := 0.0
		for _, it := range rec.Items {
			sum = round2(sum + it.TotalPrice)
		}
		rec.TotalBRL = sum
	}
	if len(rec.Items) == 0 {
		return rec, fmt.Errorf("não foi possível identificar itens na foto da nota")
	}
	return rec, nil
}

func (app *App) findCandidateTrips(householdID string, parsed NFCeParsedReceipt, reconciled []NFCeReconciledItem, storeMatch NFCeStoreMatch, targetTripID string) []NFCeTripCandidate {
	linkedKeys := make(map[string]string)
	kRows, err := app.db.Query(`SELECT trip_id, access_key FROM nfce_imports WHERE household_id = ? AND trip_id != ''`, householdID)
	if err == nil {
		defer kRows.Close()
		for kRows.Next() {
			var tid, ak string
			if err := kRows.Scan(&tid, &ak); err == nil && tid != "" {
				linkedKeys[tid] = ak
			}
		}
	}

	tRows, err := app.db.Query(
		`SELECT id, store_id, store_name, purchased_at, weekday, total_spent, items_count, buyer_name
		 FROM purchase_trips
		 WHERE household_id = ?
		 ORDER BY purchased_at DESC
		 LIMIT 15`,
		householdID,
	)
	if err != nil {
		return nil
	}

	var candidates []NFCeTripCandidate
	for tRows.Next() {
		var c NFCeTripCandidate
		var wd int
		if err := tRows.Scan(&c.ID, &c.StoreID, &c.StoreName, &c.PurchasedAt, &wd, &c.TotalSpent, &c.ItemsCount, &c.BuyerName); err == nil {
			c.WeekdayName = weekdayShortPT(wd)
			candidates = append(candidates, c)
		}
	}
	_ = tRows.Close()

	if len(candidates) == 0 {
		return nil
	}

	// Receipt reference date
	recTime := nowBRT()
	if strings.TrimSpace(parsed.IssuedAt) != "" {
		if dt, ok := parseTSBRT(parsed.IssuedAt); ok {
			recTime = dt
		}
	}
	recMid := brtMidnight(recTime)
	recItemIDs := make(map[string]bool)
	for _, ri := range reconciled {
		if ri.MatchedItemID != "" {
			recItemIDs[ri.MatchedItemID] = true
		}
	}
	normRecStore := normPT(parsed.StoreName)

	for i := range candidates {
		c := &candidates[i]
		if linkedAK := linkedKeys[c.ID]; linkedAK != "" && (parsed.AccessKey == "" || linkedAK != parsed.AccessKey) {
			c.AlreadyValidated = true
		}

		iRows, err := app.db.Query(
			`SELECT ph.id, ph.item_id, c.name, ph.qty, ph.unit, ph.pack_size, ph.unit_price, ph.total_price, ph.note
			 FROM purchase_history ph
			 JOIN catalog_items c ON c.id = ph.item_id AND c.household_id = ph.household_id
			 WHERE ph.household_id = ? AND ph.trip_id = ?
			 ORDER BY c.name ASC`,
			householdID, c.ID,
		)
		tripItemIDs := make(map[string]bool)
		if err == nil {
			for iRows.Next() {
				var tr NFCeTripItemRef
				if err := iRows.Scan(&tr.HistoryID, &tr.ItemID, &tr.Name, &tr.Qty, &tr.Unit, &tr.PackSize, &tr.UnitPrice, &tr.TotalPrice, &tr.Note); err == nil {
					c.Items = append(c.Items, tr)
					tripItemIDs[tr.ItemID] = true
				}
			}
			_ = iRows.Close()
		}

		score := 0.0
		// Store match (+0.35)
		storeMatched := false
		if storeMatch.ID != "" && c.StoreID == storeMatch.ID {
			storeMatched = true
		} else {
			normCand := normPT(c.StoreName)
			if len(normCand) >= 4 && len(normRecStore) >= 4 && (strings.Contains(normRecStore, normCand) || strings.Contains(normCand, normRecStore)) {
				storeMatched = true
			}
		}
		if storeMatched {
			score += 0.35
		}

		// Date proximity (+0.25)
		if dt, ok := parseTSBRT(c.PurchasedAt); ok {
			daysDiff := int(math.Abs(math.Round(recMid.Sub(brtMidnight(dt)).Hours() / 24.0)))
			switch {
			case daysDiff == 0:
				score += 0.25
			case daysDiff == 1:
				score += 0.18
			case daysDiff <= 3:
				score += 0.10
			case daysDiff <= 7:
				score += 0.04
			case daysDiff > 14:
				score -= 0.10
			}
		}

		// Item overlap (+0.30)
		overlap := 0
		for id := range recItemIDs {
			if tripItemIDs[id] {
				overlap++
			}
		}
		c.MatchedItemsCount = overlap
		denom := len(tripItemIDs)
		if len(recItemIDs) > denom {
			denom = len(recItemIDs)
		}
		if denom > 0 && overlap > 0 {
			score += 0.30 * (float64(overlap) / float64(denom))
		}

		// Total closeness (+0.20)
		c.TotalDiffBRL = round2(parsed.TotalBRL - c.TotalSpent)
		if c.TotalSpent > 0 && parsed.TotalBRL > 0 {
			maxTot := c.TotalSpent
			if parsed.TotalBRL > maxTot {
				maxTot = parsed.TotalBRL
			}
			pct := math.Abs(c.TotalSpent-parsed.TotalBRL) / maxTot
			switch {
			case pct <= 0.05:
				score += 0.20
			case pct <= 0.15:
				score += 0.12
			case pct <= 0.30:
				score += 0.05
			}
		}

		if score < 0 {
			score = 0
		}
		if score > 1 {
			score = 1
		}
		c.Score = round2(score)
	}

	sort.Slice(candidates, func(i, j int) bool {
		if targetTripID != "" {
			if candidates[i].ID == targetTripID {
				return true
			}
			if candidates[j].ID == targetTripID {
				return false
			}
		}
		if candidates[i].Score != candidates[j].Score {
			return candidates[i].Score > candidates[j].Score
		}
		return candidates[i].PurchasedAt > candidates[j].PurchasedAt
	})
	if len(candidates) > 8 {
		candidates = candidates[:8]
	}
	return candidates
}

func (app *App) reconcileNFCe(ctx context.Context, householdID string, parsed NFCeParsedReceipt, targetTripID string) (NFCeParseResponse, error) {
	stores, err := loadStores(app.db, householdID)
	if err != nil {
		return NFCeParseResponse{}, err
	}
	activeList, err := loadActiveList(app.db, householdID)
	if err != nil {
		return NFCeParseResponse{}, err
	}
	catalog, catMap, err := computeCatalogStats(app.db, householdID, nowBRT())
	if err != nil {
		return NFCeParseResponse{}, err
	}

	// Check aliases
	aliasMap := make(map[string]struct {
		itemID string
		note   string
	})
	aRows, err := app.db.Query(`SELECT raw_desc_norm, item_id, default_note FROM nfce_aliases WHERE household_id = ?`, householdID)
	if err == nil {
		defer aRows.Close()
		for aRows.Next() {
			var norm, iid, dn string
			if err := aRows.Scan(&norm, &iid, &dn); err == nil {
				aliasMap[norm] = struct {
					itemID string
					note   string
				}{itemID: iid, note: dn}
			}
		}
	}

	alreadyImported := false
	if parsed.AccessKey != "" {
		var cnt int
		_ = app.db.QueryRow(`SELECT COUNT(*) FROM nfce_imports WHERE household_id = ? AND access_key = ?`, householdID, parsed.AccessKey).Scan(&cnt)
		alreadyImported = cnt > 0
	}

	activeItemSet := make(map[string]bool)
	for _, li := range activeList {
		activeItemSet[li.ItemID] = true
	}

	// Pre-tokenize catalog
	candTokens := make(map[string][]string, len(catalog))
	for _, c := range catalog {
		candTokens[c.ID] = expandTokens(c.Name)
	}

	reconciled := make([]NFCeReconciledItem, 0, len(parsed.Items))
	var needsGemini []NFCeReconciledItem

	for i, ri := range parsed.Items {
		normDesc := normPT(ri.RawDesc)
		rec := NFCeReconciledItem{
			Index:            i,
			RawDesc:          ri.RawDesc,
			RawDescNorm:      normDesc,
			RawCode:          ri.RawCode,
			Qty:              ri.Qty,
			Unit:             ri.Unit,
			UnitPrice:        ri.UnitPrice,
			TotalPrice:       ri.TotalPrice,
			ExtractedNote:    ri.ExtractedNote,
			MatchStatus:      "new_in_nfce",
			MatchMethod:      "new",
			SuggestedNewName: cleanSuggestedName(ri.RawDesc),
		}

		// Tier 1: Learned alias
		if al, ok := aliasMap[normDesc]; ok {
			if c, exists := catMap[al.itemID]; exists {
				rec.MatchedItemID = c.ID
				rec.MatchedItemName = c.Name
				rec.MatchMethod = "alias"
				rec.MatchScore = 1.0
				if rec.ExtractedNote == "" && al.note != "" {
					rec.ExtractedNote = al.note
				}
			}
		}

		// Tier 2: PT-BR Semantic engine
		if rec.MatchedItemID == "" {
			rTokens := expandTokens(ri.RawDesc)
			bestScore := 0.0
			var bestCat CatalogItemView
			for _, c := range catalog {
				sc := semanticScore(rTokens, candTokens[c.ID])
				if activeItemSet[c.ID] && sc > 0.25 {
					sc += 0.08
				}
				if sc > bestScore {
					bestScore = sc
					bestCat = c
				}
			}
			if bestScore >= 0.55 {
				rec.MatchedItemID = bestCat.ID
				rec.MatchedItemName = bestCat.Name
				rec.MatchMethod = "semantic"
				if bestScore > 1.0 {
					bestScore = 1.0
				}
				rec.MatchScore = round2(bestScore)
			}
			if bestScore < 0.70 {
				needsGemini = append(needsGemini, rec)
			}
		}

		reconciled = append(reconciled, rec)
	}

	// Tier 3: Optional Gemini boost (matching + clean naming/category/note) — strictly per household
	gKey, _, _ := app.resolveHouseholdGeminiKey(householdID)
	geminiUsed := false
	if len(needsGemini) > 0 && gKey != "" {
		gEnh, used := app.geminiSemanticBoost(ctx, gKey, needsGemini, catalog)
		geminiUsed = used
		for idx, enh := range gEnh {
			if idx < 0 || idx >= len(reconciled) {
				continue
			}
			if enh.ItemID != "" {
				if c, ok := catMap[enh.ItemID]; ok {
					reconciled[idx].MatchedItemID = c.ID
					reconciled[idx].MatchedItemName = c.Name
					reconciled[idx].MatchMethod = "gemini"
					reconciled[idx].MatchScore = 0.88
				}
			}
			if enh.CleanName != "" {
				reconciled[idx].SuggestedNewName = enh.CleanName
				reconciled[idx].GeminiCleaned = true
			}
			if enh.Category != "" {
				reconciled[idx].SuggestedCategory = enh.Category
			}
			if enh.Note != "" && reconciled[idx].ExtractedNote == "" {
				reconciled[idx].ExtractedNote = enh.Note
			}
		}
	}

	// Map matched items against active_list
	usedListIDs := make(map[string]bool)
	for i := range reconciled {
		rec := &reconciled[i]
		if rec.MatchedItemID == "" {
			continue
		}
		var bestList *ShoppingListItemView
		for j := range activeList {
			li := &activeList[j]
			if li.ItemID != rec.MatchedItemID || usedListIDs[li.ID] {
				continue
			}
			if bestList == nil || (li.Checked && !bestList.Checked) {
				bestList = li
			}
		}
		if bestList == nil {
			rec.MatchStatus = "new_in_nfce"
			continue
		}
		usedListIDs[bestList.ID] = true
		rec.MatchedListID = bestList.ID
		rec.AppQty = bestList.PlannedQty
		rec.AppUnitPrice = bestList.PaidUnitPrice
		rec.AppTotalPrice = bestList.PaidTotalPrice
		rec.AppNote = bestList.Note
		if bestList.Checked {
			totDiff := rec.TotalPrice - bestList.PaidTotalPrice
			if totDiff < 0 {
				totDiff = -totDiff
			}
			qtyDiff := rec.Qty - bestList.PlannedQty
			if qtyDiff < 0 {
				qtyDiff = -qtyDiff
			}
			if totDiff <= 0.05 && qtyDiff <= 0.01 {
				rec.MatchStatus = "ok"
			} else {
				rec.MatchStatus = "diff"
			}
		} else {
			rec.MatchStatus = "on_list_unchecked"
		}
	}

	// Checked items in app that were NOT on the receipt
	var missing []NFCeMissingItem
	appCartTotal := 0.0
	for _, li := range activeList {
		if li.Checked {
			appCartTotal = round2(appCartTotal + li.PaidTotalPrice)
			if !usedListIDs[li.ID] {
				missing = append(missing, NFCeMissingItem{
					ListID:     li.ID,
					ItemID:     li.ItemID,
					Name:       li.Name,
					Qty:        li.PlannedQty,
					Unit:       li.Unit,
					UnitPrice:  li.PaidUnitPrice,
					TotalPrice: li.PaidTotalPrice,
					Note:       li.Note,
				})
			}
		}
	}

	storeMatch := matchStore(stores, parsed.StoreName, parsed.StoreCNPJ)
	candidateTrips := app.findCandidateTrips(householdID, parsed, reconciled, storeMatch, targetTripID)

	checkedCartItems := 0
	cartMatchedItems := 0
	for _, li := range activeList {
		if li.Checked {
			checkedCartItems++
		}
	}
	for _, ri := range reconciled {
		if ri.MatchedListID != "" {
			cartMatchedItems++
		}
	}

	suggestedMode := "cart"
	suggestedTripID := ""
	if targetTripID != "" {
		for _, ct := range candidateTrips {
			if ct.ID == targetTripID {
				suggestedTripID = targetTripID
				suggestedMode = "validate_trip"
				break
			}
		}
	} else if len(candidateTrips) > 0 && !candidateTrips[0].AlreadyValidated && candidateTrips[0].Score >= 0.45 {
		if checkedCartItems == 0 || (candidateTrips[0].Score >= 0.65 && candidateTrips[0].MatchedItemsCount > cartMatchedItems) {
			suggestedTripID = candidateTrips[0].ID
			suggestedMode = "validate_trip"
		}
	}

	return NFCeParseResponse{
		SourceURL:       parsed.SourceURL,
		AccessKey:       parsed.AccessKey,
		IssuedAt:        parsed.IssuedAt,
		Layout:          parsed.Layout,
		AlreadyImported: alreadyImported,
		Store:           storeMatch,
		Totals: map[string]float64{
			"nfce_total": parsed.TotalBRL,
			"app_total":  appCartTotal,
			"diff_brl":   round2(parsed.TotalBRL - appCartTotal),
		},
		Items:           reconciled,
		MissingFromNFCe: missing,
		RawItemsCount:   len(parsed.Items),
		CandidateTrips:  candidateTrips,
		SuggestedTripID: suggestedTripID,
		SuggestedMode:   suggestedMode,
		GeminiUsed:      geminiUsed || parsed.Layout == "gemini_vision",
	}, nil
}

func (app *App) handleNFCeParse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctxAuth, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}
	var req struct {
		URL          string `json:"url"`
		RawHTML      string `json:"raw_html"`
		RawText      string `json:"raw_text"`
		ImageBase64  string `json:"image_base64"`
		ImageMime    string `json:"image_mime"`
		TargetTripID string `json:"target_trip_id"`
	}
	if err := decodeJSONBodyWithLimit(w, r, &req, 4<<20); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}

	var parsed NFCeParsedReceipt
	var err error

	switch {
	case strings.TrimSpace(req.ImageBase64) != "":
		gKey, _, _ := app.resolveHouseholdGeminiKey(ctxAuth.HouseholdID)
		if gKey == "" {
			writeErr(w, http.StatusBadRequest, "Configure a chave gratuita da IA Gemini da sua Casa na aba Família para ler fotos da nota com IA (ou use o QR Code da nota).")
			return
		}
		parsed, err = app.parseNFCeWithGeminiImage(r.Context(), gKey, req.ImageBase64, req.ImageMime)
	case strings.TrimSpace(req.RawText) != "":
		parsed, err = parseNFCePlainText(req.RawText)
	case strings.TrimSpace(req.RawHTML) != "":
		parsed, err = parseNFCeHTML(req.RawHTML, strings.TrimSpace(req.URL))
	case strings.TrimSpace(req.URL) != "":
		htmlBody, finalURL, fErr := app.fetchNFCeHTML(r.Context(), req.URL)
		if errors.Is(fErr, ErrCaptchaRequired) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
				"error":            "A SEFAZ pediu verificação CAPTCHA nesta nota. Abra o link no navegador do celular, copie o texto da nota e cole abaixo.",
				"captcha_required": true,
				"url":              finalURL,
			})
			return
		}
		if fErr != nil {
			writeErr(w, http.StatusBadGateway, fErr.Error())
			return
		}
		parsed, err = parseNFCeHTML(htmlBody, finalURL)
	default:
		writeErr(w, http.StatusBadRequest, "Informe a URL do QR Code, cole o texto ou envie uma foto da nota.")
		return
	}

	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
		return
	}

	res, err := app.reconcileNFCe(r.Context(), ctxAuth.HouseholdID, parsed, strings.TrimSpace(req.TargetTripID))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao reconciliar nota com a lista: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (app *App) handleNFCeApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "Método não permitido")
		return
	}
	ctxAuth, ok := app.requireApprovedHousehold(w, r)
	if !ok {
		return
	}

	var req struct {
		Mode               string   `json:"mode"` // sync_cart | finish_trip | validate_trip
		TargetTripID       string   `json:"target_trip_id"`
		KeepTripHistoryIDs []string `json:"keep_trip_history_ids"`
		AccessKey          string   `json:"access_key"`
		IssuedAt           string   `json:"issued_at"`
		TotalBRL           float64  `json:"total_brl"`
		StoreID            string   `json:"store_id"`
		StoreName          string   `json:"store_name"`
		StoreCNPJ          string   `json:"store_cnpj"`
		StoreLegal         string   `json:"store_legal_name"`
		UncheckIDs         []string `json:"uncheck_list_ids"`
		Items              []struct {
			Action     string  `json:"action"` // apply | skip
			RawDesc    string  `json:"raw_desc"`
			RawCode    string  `json:"raw_code"`
			ItemID     string  `json:"item_id"`
			NewName    string  `json:"new_name"`
			Category   string  `json:"category"`
			ListID     string  `json:"list_id"`
			Qty        float64 `json:"qty"`
			Unit       string  `json:"unit"`
			UnitPrice  float64 `json:"unit_price"`
			TotalPrice float64 `json:"total_price"`
			Note       string  `json:"note"`
			SaveAlias  bool    `json:"save_alias"`
		} `json:"items"`
	}
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "JSON inválido")
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "sync_cart"
	}
	if mode != "sync_cart" && mode != "finish_trip" && mode != "validate_trip" {
		writeErr(w, http.StatusBadRequest, "Modo inválido (use sync_cart, finish_trip ou validate_trip)")
		return
	}

	nowStr := nowBRT().Format(time.RFC3339)
	purchaseTime := nowBRT()
	hasIssuedAt := false
	if strings.TrimSpace(req.IssuedAt) != "" {
		if parsed, ok := parseTSBRT(req.IssuedAt); ok {
			purchaseTime = parsed
			hasIssuedAt = true
		}
	}

	tx, err := app.db.Begin()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao iniciar transação")
		return
	}
	defer func() { _ = tx.Rollback() }()

	// Validate existing trip ownership before mutating anything if mode == validate_trip
	targetTripID := strings.TrimSpace(req.TargetTripID)
	var origTripStoreID, origTripStoreName, origTripPurchasedAt, origTripBuyerName string
	type oldHistRow struct {
		id, itemID, unit, note, buyerName string
		qty, packSize, unitPrice, tot     float64
		normPrice                         float64
		normBase                          string
	}
	oldByID := make(map[string]oldHistRow)
	oldByItemID := make(map[string]oldHistRow)

	if mode == "validate_trip" {
		if targetTripID == "" {
			writeErr(w, http.StatusBadRequest, "Informe a compra já finalizada (target_trip_id) para validar.")
			return
		}
		err := tx.QueryRow(
			`SELECT store_id, store_name, purchased_at, buyer_name
			 FROM purchase_trips WHERE id = ? AND household_id = ?`,
			targetTripID, ctxAuth.HouseholdID,
		).Scan(&origTripStoreID, &origTripStoreName, &origTripPurchasedAt, &origTripBuyerName)
		if err != nil {
			writeErr(w, http.StatusNotFound, "Compra não encontrada nesta Casa.")
			return
		}
		if !hasIssuedAt {
			if dt, ok := parseTSBRT(origTripPurchasedAt); ok {
				purchaseTime = dt
			}
		}

		hRows, err := tx.Query(
			`SELECT id, item_id, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, note, buyer_name
			 FROM purchase_history WHERE household_id = ? AND trip_id = ?`,
			ctxAuth.HouseholdID, targetTripID,
		)
		if err == nil {
			for hRows.Next() {
				var r oldHistRow
				if err := hRows.Scan(&r.id, &r.itemID, &r.qty, &r.unit, &r.packSize, &r.unitPrice, &r.tot, &r.normPrice, &r.normBase, &r.note, &r.buyerName); err == nil {
					oldByID[r.id] = r
					if _, exists := oldByItemID[r.itemID]; !exists {
						oldByItemID[r.itemID] = r
					}
				}
			}
			_ = hRows.Close()
		}
	}

	// Resolve or create store
	storeID := strings.TrimSpace(req.StoreID)
	storeName := strings.TrimSpace(req.StoreName)
	cnpjDigits := reDigitsOnly.ReplaceAllString(req.StoreCNPJ, "")
	legalName := strings.TrimSpace(req.StoreLegal)

	if storeID != "" {
		var dbName string
		if err := tx.QueryRow(`SELECT name FROM stores WHERE id = ? AND household_id = ?`, storeID, ctxAuth.HouseholdID).Scan(&dbName); err == nil {
			storeName = dbName
		} else {
			storeID = ""
		}
	}
	if storeID == "" {
		if storeName == "" && mode == "validate_trip" && origTripStoreName != "" {
			storeName = origTripStoreName
		}
		if storeName == "" {
			storeName = titleCaseStoreName(legalName)
		}
		err := tx.QueryRow(`SELECT id, name FROM stores WHERE household_id = ? AND LOWER(name) = LOWER(?)`, ctxAuth.HouseholdID, storeName).Scan(&storeID, &storeName)
		if err != nil {
			storeID = newID("st")
			_, err = tx.Exec(
				`INSERT INTO stores (id, household_id, name, cnpj, legal_name, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
				storeID, ctxAuth.HouseholdID, storeName, cnpjDigits, legalName, nowStr,
			)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "Erro ao criar mercado")
				return
			}
		}
	}
	if cnpjDigits != "" {
		_, _ = tx.Exec(`UPDATE stores SET cnpj = ? WHERE id = ? AND household_id = ? AND (cnpj = '' OR cnpj IS NULL)`, cnpjDigits, storeID, ctxAuth.HouseholdID)
	}
	if legalName != "" {
		_, _ = tx.Exec(`UPDATE stores SET legal_name = ? WHERE id = ? AND household_id = ? AND (legal_name = '' OR legal_name IS NULL)`, legalName, storeID, ctxAuth.HouseholdID)
	}

	if mode == "validate_trip" {
		tsISO := purchaseTime.Format(time.RFC3339)
		wd := int(purchaseTime.Weekday())
		mo := int(purchaseTime.Month())
		buyerName := origTripBuyerName
		if strings.TrimSpace(buyerName) == "" {
			buyerName = ctxAuth.DisplayName
		}

		// Delete old history rows and replace with validated receipt items + kept rows
		if _, err := tx.Exec(`DELETE FROM purchase_history WHERE household_id = ? AND trip_id = ?`, ctxAuth.HouseholdID, targetTripID); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao atualizar itens da compra")
			return
		}

		appliedCount := 0
		itemsCount := 0
		totalSpent := 0.0

		for _, it := range req.Items {
			if it.Action == "skip" {
				continue
			}
			qty := it.Qty
			if qty <= 0 {
				qty = 1
			}
			unit := normalizeUnitLabel(it.Unit)
			unitPrice := round2(it.UnitPrice)
			totPrice := round2(it.TotalPrice)
			if totPrice <= 0 && unitPrice > 0 {
				totPrice = round2(qty * unitPrice)
			}
			if unitPrice <= 0 && totPrice > 0 && qty > 0 {
				unitPrice = round2(totPrice / qty)
			}
			note := strings.TrimSpace(it.Note)

			itemID := strings.TrimSpace(it.ItemID)
			if itemID != "" {
				var checkID string
				if err := tx.QueryRow(`SELECT id FROM catalog_items WHERE id = ? AND household_id = ?`, itemID, ctxAuth.HouseholdID).Scan(&checkID); err != nil {
					itemID = ""
				}
			}
			if itemID == "" {
				nm := strings.TrimSpace(it.NewName)
				if nm == "" {
					nm = cleanSuggestedName(it.RawDesc)
				}
				if nm == "" {
					continue
				}
				cat := strings.TrimSpace(it.Category)
				if cat == "" {
					cat = "Geral"
				}
				err := tx.QueryRow(`SELECT id FROM catalog_items WHERE household_id = ? AND LOWER(name) = LOWER(?)`, ctxAuth.HouseholdID, nm).Scan(&itemID)
				if err != nil {
					itemID = newID("cat")
					_, err = tx.Exec(
						`INSERT INTO catalog_items (id, household_id, name, category, default_unit, default_pack_size, default_note, created_at)
						 VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
						itemID, ctxAuth.HouseholdID, nm, cat, unit, note, nowStr,
					)
					if err != nil {
						writeErr(w, http.StatusInternalServerError, "Erro ao cadastrar item no catálogo")
						return
					}
				}
			}

			packSize := 1.0
			histUnit := unit
			if old, ok := oldByItemID[itemID]; ok && old.packSize > 1 && (old.unit == "g" || old.unit == "ml") && (unit == "un" || unit == "pct") {
				packSize = old.packSize
				histUnit = old.unit
			}

			if note != "" {
				_, _ = tx.Exec(`UPDATE catalog_items SET default_note = ?, default_unit = ? WHERE id = ? AND household_id = ?`, note, histUnit, itemID, ctxAuth.HouseholdID)
			} else {
				_, _ = tx.Exec(`UPDATE catalog_items SET default_unit = ? WHERE id = ? AND household_id = ?`, histUnit, itemID, ctxAuth.HouseholdID)
			}

			if it.SaveAlias && strings.TrimSpace(it.RawDesc) != "" {
				normDesc := normPT(it.RawDesc)
				if normDesc != "" {
					_, _ = tx.Exec(
						`INSERT INTO nfce_aliases (id, household_id, raw_desc_norm, raw_code, item_id, default_note, created_at)
						 VALUES (?, ?, ?, ?, ?, ?, ?)
						 ON CONFLICT(household_id, raw_desc_norm) DO UPDATE SET item_id = excluded.item_id, default_note = excluded.default_note, raw_code = excluded.raw_code`,
						newID("al"), ctxAuth.HouseholdID, normDesc, strings.TrimSpace(it.RawCode), itemID, note, nowStr,
					)
				}
			}

			normPrice, normBase := computeNormalizedPrice(unitPrice, packSize, histUnit)
			if _, err := tx.Exec(
				`INSERT INTO purchase_history
				 (id, household_id, trip_id, item_id, store_id, store_name, purchased_at, weekday, month, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, note, buyer_name)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newID("ph"), ctxAuth.HouseholdID, targetTripID, itemID, storeID, storeName, tsISO, wd, mo,
				qty, histUnit, packSize, unitPrice, totPrice, normPrice, normBase, note, buyerName,
			); err != nil {
				writeErr(w, http.StatusInternalServerError, "Erro ao salvar item validado")
				return
			}
			appliedCount++
			itemsCount++
			totalSpent = round2(totalSpent + totPrice)
		}

		// Preserve explicitly kept historical rows that weren't in the receipt
		keptSeen := make(map[string]bool)
		for _, hid := range req.KeepTripHistoryIDs {
			hid = strings.TrimSpace(hid)
			if hid == "" || keptSeen[hid] {
				continue
			}
			keptSeen[hid] = true
			old, ok := oldByID[hid]
			if !ok {
				continue
			}
			if _, err := tx.Exec(
				`INSERT INTO purchase_history
				 (id, household_id, trip_id, item_id, store_id, store_name, purchased_at, weekday, month, qty, unit, pack_size, unit_price, total_price, normalized_price, normalized_base, note, buyer_name)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newID("ph"), ctxAuth.HouseholdID, targetTripID, old.itemID, storeID, storeName, tsISO, wd, mo,
				old.qty, old.unit, old.packSize, old.unitPrice, old.tot, old.normPrice, old.normBase, old.note, old.buyerName,
			); err != nil {
				writeErr(w, http.StatusInternalServerError, "Erro ao preservar item da compra")
				return
			}
			itemsCount++
			totalSpent = round2(totalSpent + old.tot)
		}

		if itemsCount == 0 {
			writeErr(w, http.StatusBadRequest, "Selecione pelo menos 1 item para validar a compra.")
			return
		}

		if _, err := tx.Exec(
			`UPDATE purchase_trips SET store_id = ?, store_name = ?, purchased_at = ?, weekday = ?, total_spent = ?, items_count = ?
			 WHERE id = ? AND household_id = ?`,
			storeID, storeName, tsISO, wd, totalSpent, itemsCount, targetTripID, ctxAuth.HouseholdID,
		); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao atualizar compra")
			return
		}

		if ak := strings.TrimSpace(req.AccessKey); ak != "" {
			totRec := req.TotalBRL
			if totRec <= 0 {
				totRec = totalSpent
			}
			_, _ = tx.Exec(
				`INSERT INTO nfce_imports (id, household_id, access_key, store_name, store_cnpj, issued_at, total_brl, trip_id, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
				 ON CONFLICT(household_id, access_key) DO UPDATE SET store_name = excluded.store_name, total_brl = excluded.total_brl, trip_id = excluded.trip_id`,
				newID("nfc"), ctxAuth.HouseholdID, ak, storeName, cnpjDigits, tsISO, round2(totRec), targetTripID, nowStr,
			)
		}

		if err := tx.Commit(); err != nil {
			writeErr(w, http.StatusInternalServerError, "Erro ao confirmar validação da compra")
			return
		}

		writeAuditLog(
			app.db, ctxAuth.HouseholdID, ctxAuth.DisplayName, "NFCE_VALIDATED_TRIP",
			fmt.Sprintf("%s · trip=%s · %d itens · R$ %.2f", storeName, targetTripID, itemsCount, totalSpent),
		)
		if ctxAuth.HouseholdID == DefaultHouseholdID {
			go app.pushHASensor()
		}

		writeJSON(w, http.StatusOK, map[string]interface{}{
			"status":        "ok",
			"mode":          mode,
			"store_id":      storeID,
			"store_name":    storeName,
			"applied_count": appliedCount,
			"trip_id":       targetTripID,
			"items_count":   itemsCount,
			"total_spent":   round2(totalSpent),
		})
		return
	}

	appliedCount := 0
	for _, it := range req.Items {
		if it.Action == "skip" {
			continue
		}
		qty := it.Qty
		if qty <= 0 {
			qty = 1
		}
		unit := normalizeUnitLabel(it.Unit)
		unitPrice := round2(it.UnitPrice)
		totPrice := round2(it.TotalPrice)
		if totPrice <= 0 && unitPrice > 0 {
			totPrice = round2(qty * unitPrice)
		}
		if unitPrice <= 0 && totPrice > 0 && qty > 0 {
			unitPrice = round2(totPrice / qty)
		}
		note := strings.TrimSpace(it.Note)

		itemID := strings.TrimSpace(it.ItemID)
		if itemID != "" {
			var checkID string
			if err := tx.QueryRow(`SELECT id FROM catalog_items WHERE id = ? AND household_id = ?`, itemID, ctxAuth.HouseholdID).Scan(&checkID); err != nil {
				itemID = ""
			}
		}
		if itemID == "" {
			nm := strings.TrimSpace(it.NewName)
			if nm == "" {
				nm = cleanSuggestedName(it.RawDesc)
			}
			if nm == "" {
				continue
			}
			err := tx.QueryRow(`SELECT id FROM catalog_items WHERE household_id = ? AND LOWER(name) = LOWER(?)`, ctxAuth.HouseholdID, nm).Scan(&itemID)
			if err != nil {
				cat := strings.TrimSpace(it.Category)
				if cat == "" {
					cat = "Geral"
				}
				itemID = newID("cat")
				_, err = tx.Exec(
					`INSERT INTO catalog_items (id, household_id, name, category, default_unit, default_pack_size, default_note, created_at)
					 VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
					itemID, ctxAuth.HouseholdID, nm, cat, unit, note, nowStr,
				)
				if err != nil {
					writeErr(w, http.StatusInternalServerError, "Erro ao cadastrar item no catálogo")
					return
				}
			}
		}

		if note != "" {
			_, _ = tx.Exec(`UPDATE catalog_items SET default_note = ?, default_unit = ? WHERE id = ? AND household_id = ?`, note, unit, itemID, ctxAuth.HouseholdID)
		} else {
			_, _ = tx.Exec(`UPDATE catalog_items SET default_unit = ? WHERE id = ? AND household_id = ?`, unit, itemID, ctxAuth.HouseholdID)
		}

		// Save alias learning
		if it.SaveAlias && strings.TrimSpace(it.RawDesc) != "" {
			normDesc := normPT(it.RawDesc)
			if normDesc != "" {
				_, _ = tx.Exec(
					`INSERT INTO nfce_aliases (id, household_id, raw_desc_norm, raw_code, item_id, default_note, created_at)
					 VALUES (?, ?, ?, ?, ?, ?, ?)
					 ON CONFLICT(household_id, raw_desc_norm) DO UPDATE SET item_id = excluded.item_id, default_note = excluded.default_note, raw_code = excluded.raw_code`,
					newID("al"), ctxAuth.HouseholdID, normDesc, strings.TrimSpace(it.RawCode), itemID, note, nowStr,
				)
			}
		}

		// Update existing list item or insert new checked item
		listID := strings.TrimSpace(it.ListID)
		if listID != "" {
			var existID string
			if err := tx.QueryRow(`SELECT id FROM shopping_list_items WHERE id = ? AND household_id = ?`, listID, ctxAuth.HouseholdID).Scan(&existID); err != nil {
				listID = ""
			}
		}
		if listID == "" {
			_ = tx.QueryRow(`SELECT id FROM shopping_list_items WHERE household_id = ? AND item_id = ? LIMIT 1`, ctxAuth.HouseholdID, itemID).Scan(&listID)
		}

		if listID != "" {
			if _, err := tx.Exec(
				`UPDATE shopping_list_items
				 SET item_id = ?, planned_qty = ?, unit = ?, note = ?, checked = 1, paid_unit_price = ?, paid_total_price = ?, store_id = ?, checked_at = ?
				 WHERE id = ? AND household_id = ?`,
				itemID, qty, unit, note, unitPrice, totPrice, storeID, nowStr, listID, ctxAuth.HouseholdID,
			); err != nil {
				writeErr(w, http.StatusInternalServerError, "Erro ao atualizar item da lista")
				return
			}
		} else {
			if _, err := tx.Exec(
				`INSERT INTO shopping_list_items
				 (id, household_id, item_id, planned_qty, unit, pack_size, note, checked, paid_unit_price, paid_total_price, store_id, checked_at, added_by, created_at)
				 VALUES (?, ?, ?, ?, ?, 1, ?, 1, ?, ?, ?, ?, ?, ?)`,
				newID("li"), ctxAuth.HouseholdID, itemID, qty, unit, note, unitPrice, totPrice, storeID, nowStr, ctxAuth.DisplayName, nowStr,
			); err != nil {
				writeErr(w, http.StatusInternalServerError, "Erro ao inserir item da nota")
				return
			}
		}
		appliedCount++
	}

	// Uncheck missing items requested by user
	for _, uid := range req.UncheckIDs {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			continue
		}
		_, _ = tx.Exec(
			`UPDATE shopping_list_items SET checked = 0, paid_total_price = 0, checked_at = '' WHERE id = ? AND household_id = ?`,
			uid, ctxAuth.HouseholdID,
		)
	}

	var tripID string
	var totalSpent float64
	var itemsCount int
	if mode == "finish_trip" {
		tripID, itemsCount, totalSpent, err = finishTripInTx(tx, ctxAuth.HouseholdID, ctxAuth.DisplayName, storeID, storeName, purchaseTime)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	// Save receipt import fingerprint
	if ak := strings.TrimSpace(req.AccessKey); ak != "" {
		totRec := req.TotalBRL
		if totRec <= 0 {
			totRec = totalSpent
		}
		_, _ = tx.Exec(
			`INSERT INTO nfce_imports (id, household_id, access_key, store_name, store_cnpj, issued_at, total_brl, trip_id, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(household_id, access_key) DO UPDATE SET store_name = excluded.store_name, total_brl = excluded.total_brl, trip_id = COALESCE(NULLIF(excluded.trip_id,''), nfce_imports.trip_id)`,
			newID("nfc"), ctxAuth.HouseholdID, ak, storeName, cnpjDigits, purchaseTime.Format(time.RFC3339), round2(totRec), tripID, nowStr,
		)
	}

	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "Erro ao confirmar importação da nota")
		return
	}

	writeAuditLog(
		app.db, ctxAuth.HouseholdID, ctxAuth.DisplayName, "NFCE_APPLIED",
		fmt.Sprintf("%s · mode=%s · %d itens aplicados · R$ %.2f", storeName, mode, appliedCount, round2(req.TotalBRL)),
	)
	if ctxAuth.HouseholdID == DefaultHouseholdID {
		go app.pushHASensor()
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":        "ok",
		"mode":          mode,
		"store_id":      storeID,
		"store_name":    storeName,
		"applied_count": appliedCount,
		"trip_id":       tripID,
		"items_count":   itemsCount,
		"total_spent":   round2(totalSpent),
	})
}
