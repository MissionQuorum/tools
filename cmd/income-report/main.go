package main

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	blockscoutV2     = "https://celo.blockscout.com/api/v2"
	cryptocompareAPI = "https://min-api.cryptocompare.com/data/v2/histoday"

	celoToken = "0x471ece3750da237f93b8e339c536989b8978a438"
	cusdToken = "0x765de816845861e75a25fca122bb6898b8b1282a"

	apiDelay = 300 * time.Millisecond
)

var tokenNames = map[string]string{
	celoToken: "CELO",
	cusdToken: "cUSD",
}

type IncomeEntry struct {
	Description string
	Date        time.Time
	Token       string
	Amount      float64
	TxHash      string
	ToLabel     string
}

// Blockscout V2 token transfer response
type v2TokenTransferResponse struct {
	Items          []v2TokenTransfer `json:"items"`
	NextPageParams *json.RawMessage  `json:"next_page_params"`
}

type v2TokenTransfer struct {
	BlockNumber int    `json:"block_number"`
	Timestamp   string `json:"timestamp"`
	TxHash      string `json:"tx_hash"`
	Type        string `json:"type"`
	From        struct {
		Hash string `json:"hash"`
	} `json:"from"`
	To struct {
		Hash string `json:"hash"`
	} `json:"to"`
	Token struct {
		AddressHash string `json:"address_hash"`
		Symbol      string `json:"symbol"`
		Decimals    string `json:"decimals"`
		Type        string `json:"type"`
	} `json:"token"`
	Total struct {
		Value    string `json:"value"`
		Decimals string `json:"decimals"`
	} `json:"total"`
}

type cryptoCompareResponse struct {
	Response string `json:"Response"`
	Data     struct {
		Data []struct {
			Time  int64   `json:"time"`
			Close float64 `json:"close"`
		} `json:"Data"`
	} `json:"Data"`
}

func main() {
	year := flag.Int("year", 2025, "Year to report on")
	output := flag.String("output", "", "Output CSV file (default: income_report_YEAR.csv)")
	addressesDir := flag.String("addresses-dir", "mq-secrets/addresses", "Directory containing .pub address files")
	flag.Parse()

	if *output == "" {
		*output = fmt.Sprintf("income_report_%d.csv", *year)
	}

	fmt.Println("Using Blockscout V2 API")

	// Load addresses
	addresses, err := loadAddresses(*addressesDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading addresses: %v\n", err)
		os.Exit(1)
	}

	incomeAddrs := getIncomeAddresses(addresses)
	allOwn := make(map[string]bool)
	for _, addr := range addresses {
		allOwn[strings.ToLower(addr)] = true
	}

	fmt.Printf("Loaded %d addresses, %d income-receiving:\n", len(addresses), len(incomeAddrs))
	keys := make([]string, 0, len(incomeAddrs))
	for addr := range incomeAddrs {
		keys = append(keys, addr)
	}
	sort.Strings(keys)
	for _, addr := range keys {
		fmt.Printf("  %s: %s\n", incomeAddrs[addr], addr)
	}

	yearStart := time.Date(*year, 1, 1, 0, 0, 0, 0, time.UTC)
	yearEnd := time.Date(*year+1, 1, 1, 0, 0, 0, 0, time.UTC)

	// Fetch transfers for each income address
	var allIncome []IncomeEntry
	var fetchErrors []string

	for _, addr := range keys {
		label := incomeAddrs[addr]
		fmt.Printf("\nFetching token transfers for %s (%s...)...\n", label, addr[:10])

		// Find the original-case address for the API
		origAddr := addr
		for _, a := range addresses {
			if strings.ToLower(a) == addr {
				origAddr = a
				break
			}
		}

		transfers, err := getV2TokenTransfers(origAddr, yearStart, yearEnd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  Error (partial data may be included): %v\n", err)
			fetchErrors = append(fetchErrors, fmt.Sprintf("%s: %v", label, err))
		}

		count := 0
		for _, tx := range transfers {
			ts, err := time.Parse(time.RFC3339Nano, tx.Timestamp)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  Warning: skipping transfer with unparseable timestamp %q: %v\n", tx.Timestamp, err)
				continue
			}
			// Filter by year (defensive, API should already filter)
			if ts.Before(yearStart) || !ts.Before(yearEnd) {
				continue
			}

			entry, ok := classifyV2Transfer(tx, ts, incomeAddrs, allOwn)
			if !ok {
				continue
			}
			allIncome = append(allIncome, entry)
			count++
		}
		fmt.Printf("  Found %d income transactions (from %d total transfers)\n", count, len(transfers))
	}

	if len(fetchErrors) > 0 {
		fmt.Fprintf(os.Stderr, "\nWARNING: %d address(es) had fetch errors (results may be incomplete):\n", len(fetchErrors))
		for _, e := range fetchErrors {
			fmt.Fprintf(os.Stderr, "  - %s\n", e)
		}
	}

	sort.Slice(allIncome, func(i, j int) bool {
		return allIncome[i].Date.Before(allIncome[j].Date)
	})

	fmt.Printf("\n%s\n", strings.Repeat("=", 60))
	fmt.Printf("Total income transactions found: %d\n", len(allIncome))

	if len(allIncome) == 0 {
		fmt.Println("No income found. Exiting.")
		return
	}

	// Fetch CELO prices
	celoPrices, err := fetchCeloDailyPrices(*year)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error fetching CELO prices: %v\n", err)
		os.Exit(1)
	}

	// Write CSV
	fmt.Printf("\nWriting report to %s...\n", *output)
	f, err := os.Create(*output)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error creating output file: %v\n", err)
		os.Exit(1)
	}
	defer f.Close()

	w := csv.NewWriter(f)
	w.Comma = '\t'
	w.Write([]string{"Description", "Date", "Token", "Amount", "Price", "Value"})

	totalValue := 0.0
	for _, item := range allIncome {
		dateStr := fmt.Sprintf("%d/%d/%d", item.Date.Month(), item.Date.Day(), item.Date.Year())

		var price float64
		switch item.Token {
		case "cUSD":
			price = 1.0
		case "CELO":
			price = celoPrices[dateStr]
			if price == 0 {
				for _, delta := range []int{1, -1, 2, -2} {
					altDate := item.Date.AddDate(0, 0, delta)
					altStr := fmt.Sprintf("%d/%d/%d", altDate.Month(), altDate.Day(), altDate.Year())
					if p, ok := celoPrices[altStr]; ok {
						price = p
						break
					}
				}
			}
		}

		value := item.Amount * price
		totalValue += value

		w.Write([]string{
			item.Description,
			dateStr,
			item.Token,
			formatFloat(item.Amount),
			formatFloat(price),
			formatFloat(value),
		})
	}

	w.Flush()
	if err := w.Error(); err != nil {
		fmt.Fprintf(os.Stderr, "Error writing CSV: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Total estimated value: $%.2f\n", totalValue)
	fmt.Printf("Report written to %s\n", *output)
}

func loadAddresses(dir string) (map[string]string, error) {
	addresses := make(map[string]string)
	entries, err := filepath.Glob(filepath.Join(dir, "rc1-*.pub"))
	if err != nil {
		return nil, err
	}
	for _, path := range entries {
		name := strings.TrimSuffix(filepath.Base(path), ".pub")
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		addresses[name] = strings.TrimSpace(string(data))
	}
	return addresses, nil
}

func getIncomeAddresses(addresses map[string]string) map[string]string {
	income := make(map[string]string)
	for name, addr := range addresses {
		if strings.Contains(name, "release-gold-contract") || strings.Contains(name, "beneficiary") {
			income[strings.ToLower(addr)] = name
		}
	}
	return income
}

func httpGetJSON(reqURL string, target any) error {
	time.Sleep(apiDelay)

	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			delay := time.Duration(attempt*3) * time.Second
			fmt.Printf("    Retrying in %v (attempt %d/5)...\n", delay, attempt+1)
			time.Sleep(delay)
		}

		resp, err := http.Get(reqURL)
		if err != nil {
			lastErr = err
			continue
		}

		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
			continue
		}

		if resp.StatusCode != 200 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
		}

		err = json.NewDecoder(resp.Body).Decode(target)
		resp.Body.Close()
		return err
	}
	return fmt.Errorf("request failed after 5 retries: %w", lastErr)
}

const maxPages = 500 // safety limit to prevent infinite pagination

func getV2TokenTransfers(address string, start, end time.Time) ([]v2TokenTransfer, error) {
	var all []v2TokenTransfer

	// Blockscout V2 supports start_block/end_block query params for filtering.
	// It also returns results in descending order by default, so we paginate
	// until we see transfers older than our start date.
	baseURL := fmt.Sprintf("%s/addresses/%s/token-transfers?type=ERC-20&filter=to",
		blockscoutV2, url.PathEscape(address))
	nextURL := baseURL

	for page := 0; page < maxPages; page++ {
		var resp v2TokenTransferResponse
		if err := httpGetJSON(nextURL, &resp); err != nil {
			return all, err
		}

		if len(resp.Items) == 0 {
			break
		}

		// Check if we've gone past our date range (results are desc by default)
		reachedBeforeStart := false
		for _, tx := range resp.Items {
			ts, err := time.Parse(time.RFC3339Nano, tx.Timestamp)
			if err != nil {
				all = append(all, tx) // include it, let caller handle
				continue
			}
			if ts.Before(start) {
				reachedBeforeStart = true
				break
			}
			if !ts.Before(end) {
				continue // skip transfers after our range
			}
			all = append(all, tx)
		}

		if reachedBeforeStart {
			break
		}

		if resp.NextPageParams == nil {
			break
		}

		// Parse next_page_params and build next URL
		var params map[string]any
		if err := json.Unmarshal(*resp.NextPageParams, &params); err != nil {
			break
		}

		u, _ := url.Parse(baseURL)
		q := u.Query()
		for k, v := range params {
			switch val := v.(type) {
			case float64:
				q.Set(k, strconv.Itoa(int(val)))
			case string:
				q.Set(k, val)
			}
		}
		u.RawQuery = q.Encode()
		nextURL = u.String()
	}

	return all, nil
}

func weiToFloat(weiStr string, decimals int) float64 {
	wei := new(big.Int)
	if _, ok := wei.SetString(weiStr, 10); !ok {
		fmt.Fprintf(os.Stderr, "  Warning: could not parse value %q as integer\n", weiStr)
		return 0
	}
	if wei.Sign() == 0 {
		return 0
	}
	divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	f, _ := new(big.Float).SetPrec(128).Quo(
		new(big.Float).SetPrec(128).SetInt(wei),
		new(big.Float).SetPrec(128).SetInt(divisor),
	).Float64()
	return f
}

func classifyV2Transfer(tx v2TokenTransfer, ts time.Time, incomeAddrs map[string]string, allOwn map[string]bool) (IncomeEntry, bool) {
	toAddr := strings.ToLower(tx.To.Hash)
	fromAddr := strings.ToLower(tx.From.Hash)

	label, isIncome := incomeAddrs[toAddr]
	if !isIncome {
		return IncomeEntry{}, false
	}

	// Skip transfers between our own addresses
	if allOwn[fromAddr] {
		return IncomeEntry{}, false
	}

	tokenAddr := strings.ToLower(tx.Token.AddressHash)
	tokenName := tokenNames[tokenAddr]
	if tokenName == "" {
		tokenName = tx.Token.Symbol
		if tokenName == "" {
			tokenName = "UNKNOWN"
		}
	}

	decimals := 18
	if tx.Token.Decimals != "" {
		if d, err := strconv.Atoi(tx.Token.Decimals); err == nil {
			decimals = d
		}
	}

	valueStr := tx.Total.Value
	if valueStr == "" {
		return IncomeEntry{}, false
	}
	amount := weiToFloat(valueStr, decimals)
	if amount == 0 {
		return IncomeEntry{}, false
	}

	var description string
	switch {
	case strings.Contains(label, "group") && tokenName == "cUSD":
		description = "Group commission"
	case strings.Contains(label, "group"):
		description = "Group voting rewards"
	case strings.Contains(label, "validator") && tokenName == "cUSD":
		description = "Validator payment"
	case strings.Contains(label, "validator"):
		description = "Voting rewards"
	case strings.Contains(label, "beneficiary") && tokenName == "cUSD":
		description = "Reward withdrawal (cUSD)"
	case strings.Contains(label, "beneficiary"):
		description = "Reward withdrawal"
	default:
		description = "Other income"
	}

	return IncomeEntry{
		Description: description,
		Date:        ts,
		Token:       tokenName,
		Amount:      amount,
		TxHash:      tx.TxHash,
		ToLabel:     label,
	}, true
}

func fetchCeloDailyPrices(year int) (map[string]float64, error) {
	fmt.Println("Fetching CELO historical prices from CryptoCompare...")

	prices := make(map[string]float64)

	end := time.Date(year, 12, 31, 23, 59, 59, 0, time.UTC)
	now := time.Now().UTC()
	if end.After(now) {
		end = now
	}

	days := int(end.Sub(time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)).Hours() / 24)
	if days < 1 {
		days = 1
	}

	u := fmt.Sprintf("%s?fsym=CELO&tsym=USD&limit=%d&toTs=%d",
		cryptocompareAPI, days, end.Unix())

	var ccResp cryptoCompareResponse
	if err := httpGetJSON(u, &ccResp); err != nil {
		return nil, err
	}

	if ccResp.Response != "Success" {
		return nil, fmt.Errorf("CryptoCompare error: %s", ccResp.Response)
	}

	for _, d := range ccResp.Data.Data {
		ts := time.Unix(d.Time, 0).UTC()
		if ts.Year() == year {
			dateStr := fmt.Sprintf("%d/%d/%d", ts.Month(), ts.Day(), ts.Year())
			prices[dateStr] = d.Close
		}
	}

	fmt.Printf("  Got prices for %d days\n", len(prices))
	return prices, nil
}

func formatFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', 10, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	return s
}
