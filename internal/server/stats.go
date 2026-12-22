package server

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/d0linger/treckrr/internal/models"
	"github.com/d0linger/treckrr/internal/store"
	"github.com/d0linger/treckrr/internal/web"
)

// sparkView holds the SVG geometry for a tile's trend sparkline (viewBox
// 0 0 100 32). Everything rides on SVG attributes — CSP-safe. End marks the
// current (last) year for the endpoint dot; Points carry per-year tooltip
// labels and a full-height hit column for hover/tap.
type sparkView struct {
	Line, Area string
	EndX, EndY string
	Points     []sparkPoint
}

type sparkPoint struct {
	X, Y, Tip  string
	HitX, HitW string // full-height hover/tap column around the point
}

// makeSpark normalises a value series into an SVG sparkline. Returns nil for
// fewer than three points — two years is a single straight segment that adds
// nothing the delta chip doesn't, so the KPI falls back to a prev-vs-current
// bar pair (makeBarPair). years/fmtVal build the per-point tooltip.
func makeSpark(vals []decimal.Decimal, years []int, fmtVal func(decimal.Decimal) string) *sparkView {
	n := len(vals)
	if n < 3 {
		return nil
	}
	fs := make([]float64, n)
	lo, hi := math.Inf(1), math.Inf(-1)
	for i, v := range vals {
		f, _ := v.Float64()
		fs[i] = f
		lo, hi = min(lo, f), max(hi, f)
	}
	rng := hi - lo
	half := 50.0 / float64(n-1)
	var b strings.Builder
	pts := make([]sparkPoint, n)
	var lastX, lastY float64
	for i, f := range fs {
		x := float64(i) / float64(n-1) * 100
		y := 15.5 // a flat (no-variance) series draws a centered line
		if rng > 0 {
			y = 29 - (f-lo)/rng*27 // y in ~2..29 (SVG y grows downward)
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%.1f,%.1f", x, y)
		tip := ""
		if i < len(years) {
			tip = strconv.Itoa(years[i]) + " · " + fmtVal(vals[i])
		}
		hx := max(0, x-half)
		pts[i] = sparkPoint{
			X: fmt.Sprintf("%.1f", x), Y: fmt.Sprintf("%.1f", y), Tip: tip,
			HitX: fmt.Sprintf("%.1f", hx), HitW: fmt.Sprintf("%.1f", min(100, x+half)-hx),
		}
		lastX, lastY = x, y
	}
	line := b.String()
	return &sparkView{
		Line: line, Area: line + " 100.0,32 0.0,32",
		EndX: fmt.Sprintf("%.1f", lastX), EndY: fmt.Sprintf("%.1f", lastY),
		Points: pts,
	}
}

// barPair is a two-bar "previous vs current" mini chart for a KPI tile, shown
// when there aren't yet enough years for a trend line. Geometry is precomputed
// (SVG viewBox 0 0 40 34, bars grow up from y=32) so no CSP-blocked inline
// style is needed.
type barPair struct {
	PrevH, PrevY, CurH, CurY string
	PrevVal, CurVal          string // formatted labels (money / hours)
	PrevYear, CurYear        int
}

func makeBarPair(prev, cur decimal.Decimal, prevYear, curYear int, fmtVal func(decimal.Decimal) string) *barPair {
	pf, _ := prev.Float64()
	cf, _ := cur.Float64()
	peak := max(pf, cf)
	if peak <= 0 {
		peak = 1
	}
	const base, maxH = 32.0, 28.0
	ph := max(2, pf/peak*maxH)
	ch := max(2, cf/peak*maxH)
	f := func(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) }
	return &barPair{
		PrevH: f(ph), PrevY: f(base - ph),
		CurH: f(ch), CurY: f(base - ch),
		PrevVal: fmtVal(prev), CurVal: fmtVal(cur),
		PrevYear: prevYear, CurYear: curYear,
	}
}

// aggRow is one aggregated statistic line (used for KPI lists and bar charts).
type aggRow struct {
	Label string
	Hours decimal.Decimal
	Cost  decimal.Decimal
	// URL makes a bar clickable: the chart names a figure, the link shows the
	// bookings behind it (Ausbaukarte 82). Empty = not drillable.
	URL string
}

// ledgerBar is one bar of the per-neighbor verrechnung chart. Amount is the
// signed value shown as the label; Bar its magnitude. Half/OweX are SVG
// attribute strings for the diverging chart (a rect's width and, for a payable,
// its left edge), each as a percentage of the axis where the center is 50%.
type ledgerBar struct {
	Name   string
	Amount decimal.Decimal
	Bar    decimal.Decimal
	Half   string // bar width = magnitude/max * 50%
	OweX   string // left edge for an "owe" bar = 50% − Half
}

// filterPeriodDays keeps the entries whose calendar day falls inside the
// inclusive [from, to] window, comparing formatted days so the DATE column's
// UTC midnight and parseDay's local midnight can never disagree.
func filterPeriodDays(entries []models.Entry, from, to time.Time) []models.Entry {
	const day = "2006-01-02"
	fromDay, toDay := "", ""
	if !from.IsZero() {
		fromDay = from.Format(day)
	}
	if !to.IsZero() {
		toDay = to.Format(day)
	}
	kept := entries[:0]
	for _, e := range entries {
		d := e.Date.Format(day)
		if fromDay != "" && d < fromDay {
			continue
		}
		if toDay != "" && d > toDay {
			continue
		}
		kept = append(kept, e)
	}
	return kept
}

// aggregate groups entries by the key returned from keyFn, summing hours/cost,
// then returns rows sorted by cost descending. Voided entries are skipped.
func aggregate(entries []models.Entry, keyFn func(models.Entry) string) []aggRow {
	order := []string{}
	byKey := map[string]*aggRow{}
	for _, e := range entries {
		if e.Voided {
			continue
		}
		k := keyFn(e)
		row, ok := byKey[k]
		if !ok {
			row = &aggRow{Label: k}
			byKey[k] = row
			order = append(order, k)
		}
		row.Hours = row.Hours.Add(e.Hours)
		row.Cost = row.Cost.Add(e.Cost)
	}
	out := make([]aggRow, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Cost.GreaterThan(out[j].Cost) })
	return out
}

// maxCost returns the largest cost in the rows (for bar-chart scaling).
func maxCost(rows []aggRow) decimal.Decimal {
	m := decimal.Zero
	for _, r := range rows {
		if r.Cost.GreaterThan(m) {
			m = r.Cost
		}
	}
	return m
}

// maxHours returns the largest hours value in the rows (for scaling an
// hours-based bar chart).
func maxHours(rows []aggRow) decimal.Decimal {
	m := decimal.Zero
	for _, r := range rows {
		if r.Hours.GreaterThan(m) {
			m = r.Hours
		}
	}
	return m
}

// aggregateMachineHours sums each booking's hours onto every machine it ran (a
// booking's MachineLabels is the comma-joined set). Cost is intentionally left out:
// a rig's cost belongs to the whole combination, not one machine, so only the
// unambiguous hours-of-use is reported. Rows are sorted by hours descending.
func aggregateMachineHours(entries []models.Entry) []aggRow {
	order := []string{}
	byKey := map[string]*aggRow{}
	for _, e := range entries {
		if e.Voided || strings.TrimSpace(e.MachineLabels) == "" {
			continue
		}
		// MachineLabels is joined with ", " (see entries.go), so split on that exact
		// separator — splitting on "," alone would tear a name that itself contains a
		// comma (e.g. "Ladewagen, klein") into two phantom machines.
		for _, name := range strings.Split(e.MachineLabels, ", ") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			row, ok := byKey[name]
			if !ok {
				row = &aggRow{Label: name}
				byKey[name] = row
				order = append(order, name)
			}
			row.Hours = row.Hours.Add(e.Hours)
		}
	}
	out := make([]aggRow, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hours.GreaterThan(out[j].Hours) })
	return out
}

// yearStat is one row of the all-years overview.
type yearStat struct {
	Year      int
	YearID    int64
	Cost      decimal.Decimal // Leistungen (bookings)
	Hours     decimal.Decimal
	Ledger    decimal.Decimal // signed ledger sum (verrechnung)
	Net       decimal.Decimal // Cost + Ledger
	PaidCost  decimal.Decimal
	OpenCost  decimal.Decimal
	Credit    decimal.Decimal // per-neighbor overpayments/credits, netted out of OpenCost
	Completed bool
	PaidPct   string // paid share of (paid+open), e.g. "43.0%", for the pay bar
}

// payPct returns the paid share of (paid+open) as an SVG-width string clamped
// to 0–100%.
func payPct(paid, open decimal.Decimal) string {
	total := paid.Add(open)
	if total.IsZero() {
		return "0%"
	}
	p := paid.Div(total).Mul(decimal.NewFromInt(100))
	if p.GreaterThan(decimal.NewFromInt(100)) {
		p = decimal.NewFromInt(100)
	}
	if p.IsNegative() {
		p = decimal.Zero
	}
	return p.StringFixed(1) + "%"
}

// handleStatsAll renders a cross-year overview: per-year revenue, hours and
// paid/open split, a revenue-per-year bar chart, and grand totals.
func (s *Server) handleStatsAll(w http.ResponseWriter, r *http.Request) {
	activeYear, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	years, err := s.store.ListBillingYears(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}

	stats := make([]yearStat, 0, len(years))
	revenue := make([]aggRow, 0, len(years))
	var grandCost, grandHours, grandLedger, grandPaid, grandOpen, grandCredit decimal.Decimal
	hasLedger := false // true if any single year has ledger activity
	// One aggregate query for every year's bookings/hours/ledger, keyed by year
	// id, instead of loading all entry rows per year (N+1).
	totals, err := s.store.YearlyTotals(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	totalByID := make(map[int64]store.YearTotal, len(totals))
	for _, t := range totals {
		totalByID[t.YearID] = t
	}
	// Same one-query-for-all-years treatment as YearlyTotals above; this used to
	// be a YearPaymentTotals call per year inside the loop below.
	payByID, err := s.store.AllYearPaymentTotals(r.Context())
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	for _, y := range years {
		t := totalByID[y.ID]
		cost, hours, led := t.Cost, t.Hours, t.Ledger
		p := payByID[y.ID]
		paid, open, credit := p.Paid, p.Open, p.Credit
		if !led.IsZero() {
			hasLedger = true
		}
		stats = append(stats, yearStat{
			Year: y.Year, YearID: y.ID, Cost: cost, Hours: hours,
			Ledger: led, Net: cost.Add(led),
			PaidCost: paid, OpenCost: open, Credit: credit, Completed: y.Completed(),
			PaidPct: payPct(paid, open),
		})
		revenue = append(revenue, aggRow{Label: strconv.Itoa(y.Year), Hours: hours, Cost: cost})
		grandCost = grandCost.Add(cost)
		grandHours = grandHours.Add(hours)
		grandLedger = grandLedger.Add(led)
		grandPaid = grandPaid.Add(paid)
		grandOpen = grandOpen.Add(open)
		grandCredit = grandCredit.Add(credit)
	}

	data := s.newPage(w, r, "Statistik – Alle Jahre", "stats_all")
	data["Years"] = years
	data["Year"] = activeYear
	data["YearNavPath"] = "/stats"
	data["Stats"] = stats
	data["Revenue"] = revenue
	data["RevenueMax"] = maxCost(revenue)
	data["GrandCost"] = grandCost
	data["GrandHours"] = grandHours
	data["GrandLedger"] = grandLedger
	data["GrandNet"] = grandCost.Add(grandLedger)
	data["HasLedger"] = hasLedger
	data["GrandPaid"] = grandPaid
	data["GrandOpen"] = grandOpen
	data["GrandCredit"] = grandCredit
	data["GrandPaidPct"] = payPct(grandPaid, grandOpen)
	s.render(w, r, "stats_all", data)
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	entries, err := s.store.ListEntriesByYear(r.Context(), year.ID)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	// Zeitraum (Ausbaukarte 82). The year's entries are already in hand, so the
	// window is applied here instead of adding a second query path; the machine
	// and unit aggregations below take the same bounds in SQL.
	from, to := parseDay(r.URL.Query().Get("from")), parseDay(r.URL.Query().Get("to"))
	periodActive := !from.IsZero() || !to.IsZero()
	if periodActive {
		// Compare calendar DAYS, not instants: e.Date scans from the DATE column
		// as midnight UTC while parseDay yields LOCAL midnight (the audit filter
		// needs the local instant) — an instant comparison would drop every
		// booking on the inclusive "to" day, while the SQL aggregates below
		// ($::date, <=) keep it, and the page would disagree with itself.
		entries = filterPeriodDays(entries, from, to)
	}

	// Neighbor id -> name for the by-neighbor aggregation.
	names := map[int64]string{}
	if ns, err := s.store.ListNeighbors(r.Context()); err == nil {
		for _, n := range ns {
			names[n.ID] = n.Name
		}
	}

	var totalCost, totalHours decimal.Decimal
	for _, e := range entries {
		if e.Voided {
			continue
		}
		totalCost = totalCost.Add(e.Cost)
		totalHours = totalHours.Add(e.Hours)
	}

	byNeighbor := aggregate(entries, func(e models.Entry) string { return names[e.NeighborID] })
	byTask := aggregate(entries, func(e models.Entry) string { return e.TaskLabel })
	byTractor := aggregate(entries, func(e models.Entry) string { return e.TractorLabel })
	// Stunden je Maschine: a booking can run several machines (MachineLabels is the
	// comma-joined set), and its cost is for the whole rig — so cost can't be split
	// per machine cleanly. Hours-of-use CAN: attribute the booking's hours to each
	// machine it ran. Answers "which machine is used most this year".
	byMachine := aggregateMachineHours(entries)
	// Drilldown (Ausbaukarte 82): every bar links to the bookings behind it,
	// carrying the same period so the list shows what the chart counted.
	period := statsPeriodQuery(r)
	ids := map[string]int64{}
	for id, n := range names {
		ids[n] = id
	}
	for i := range byNeighbor {
		if id, ok := ids[byNeighbor[i].Label]; ok {
			byNeighbor[i].URL = fmt.Sprintf("/buchungen?year=%d&neighbor_id=%d%s", year.ID, id, period)
		}
	}
	for i := range byTask {
		if byTask[i].Label == "" {
			byTask[i].Label = "Ohne Tätigkeit"
			continue // No exact-match task filter exists for a missing label.
		}
		byTask[i].URL = fmt.Sprintf("/buchungen?year=%d&task=%s%s", year.ID, url.QueryEscape(byTask[i].Label), period)
	}

	machineUsage, err := s.store.MachineUsageForYear(r.Context(), year.ID, from, to)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	unitMetrics, err := s.store.UnitMetricsForYear(r.Context(), year.ID, from, to)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	fieldStats, err := s.store.FieldStatsForYear(r.Context(), year.ID, nil, from, to)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}

	// Payments and counterclaims settle the whole year's account; they cannot be
	// attributed to a period. Beside figures of a selected period they would add
	// up to a net result that is true for neither, so a period omits them.
	var paidCost, openCost, creditCost decimal.Decimal
	var results []store.YearNeighborResult
	if !periodActive {
		// Payment split (paid vs open), computed in a single query.
		paidCost, openCost, creditCost, err = s.store.YearPaymentTotals(r.Context(), year.ID)
		if err != nil {
			s.serverError(w, r.URL.Path, err)
			return
		}
		// Derive the ledger total, the bar chart and HasLedger from the rows — so a
		// year whose postings net to zero across neighbors (e.g. +50/-50) still
		// shows the chart instead of vanishing.
		results, err = s.store.YearNeighborResults(r.Context(), year.ID)
		if err != nil {
			s.serverError(w, r.URL.Path, err)
			return
		}
	}
	var ledgerSum, ledgerMax decimal.Decimal
	ledgerBars := make([]ledgerBar, 0, len(results))
	for _, res := range results {
		ledgerSum = ledgerSum.Add(res.Ledger)
		if res.Ledger.IsZero() {
			continue
		}
		abs := res.Ledger.Abs()
		ledgerBars = append(ledgerBars, ledgerBar{Name: res.Name, Amount: res.Ledger, Bar: abs})
		if abs.GreaterThan(ledgerMax) {
			ledgerMax = abs
		}
	}
	sort.Slice(ledgerBars, func(i, j int) bool { return ledgerBars[i].Bar.GreaterThan(ledgerBars[j].Bar) })
	// Precompute SVG geometry (half-axis width + owe left edge) as percentage
	// strings — set on the rect as attributes, so no CSP-blocked inline styles.
	fifty := decimal.NewFromInt(50)
	for i := range ledgerBars {
		half := decimal.Zero
		if ledgerMax.IsPositive() {
			half = ledgerBars[i].Bar.Div(ledgerMax).Mul(fifty)
		}
		ledgerBars[i].Half = half.StringFixed(2) + "%"
		ledgerBars[i].OweX = fifty.Sub(half).StringFixed(2) + "%"
	}

	// Mini trend sparklines from the per-year series (decorative — a failure
	// here simply omits them rather than failing the page).
	var revSpark, hoursSpark, netSpark *sparkView
	// A period filter makes these misleading: a sparkline point and the
	// year-over-year comparison are whole YEARS, while the KPI beside them is
	// the selected window. Under a filter they are omitted rather than shown
	// with a quietly different meaning.
	if totals, err := s.store.YearlyTotals(r.Context()); err == nil && len(totals) >= 3 && !periodActive {
		rev := make([]decimal.Decimal, len(totals))
		hrs := make([]decimal.Decimal, len(totals))
		net := make([]decimal.Decimal, len(totals))
		years := make([]int, len(totals))
		for i, t := range totals {
			rev[i], hrs[i], net[i] = t.Cost, t.Hours, t.Cost.Add(t.Ledger)
			years[i] = t.Year
		}
		hoursFmt := func(v decimal.Decimal) string { return web.Num(v) + " h" }
		revSpark = makeSpark(rev, years, web.Money)
		hoursSpark = makeSpark(hrs, years, hoursFmt)
		netSpark = makeSpark(net, years, web.Money)
	}

	data := s.newPage(w, r, "Statistik", "stats")
	if err := s.withYearSelector(r, data, year); err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	data["TotalCost"] = totalCost
	data["TotalHours"] = totalHours
	data["PaidCost"] = paidCost
	data["OpenCost"] = openCost
	data["CreditCost"] = creditCost
	data["LedgerSum"] = ledgerSum
	data["NetResult"] = totalCost.Add(ledgerSum)
	data["RevSpark"] = revSpark
	data["HoursSpark"] = hoursSpark
	data["NetSpark"] = netSpark
	data["HasLedger"] = len(ledgerBars) > 0
	data["LedgerBars"] = ledgerBars
	data["LedgerBarsMax"] = ledgerMax
	data["Completed"] = year.Completed()
	data["ByNeighbor"] = byNeighbor
	data["ByNeighborMax"] = maxCost(byNeighbor)
	data["ByTask"] = byTask
	data["ByTaskMax"] = maxCost(byTask)
	data["ByTractor"] = byTractor
	data["ByTractorMax"] = maxCost(byTractor)
	data["ByMachine"] = byMachine
	data["ByMachineMax"] = maxHours(byMachine)
	data["MachineUsage"] = machineUsage
	type unitView struct {
		store.UnitMetric
		URL string
	}
	units := make([]unitView, 0, len(unitMetrics))
	for _, m := range unitMetrics {
		link := fmt.Sprintf("/buchungen?year=%d&task=%s&unit=%s%s", year.ID, url.QueryEscape(m.Task), url.QueryEscape(m.Unit), period)
		units = append(units, unitView{m, link})
	}
	type fieldView struct {
		store.FieldStat
		URL string
	}
	fields := make([]fieldView, 0, len(fieldStats))
	for _, f := range fieldStats {
		link := fmt.Sprintf("/buchungen?year=%d&neighbor_id=%d&task=%s%s", year.ID, f.NeighborID, url.QueryEscape(f.Label), period)
		fields = append(fields, fieldView{f, link})
	}
	data["UnitMetrics"] = units
	data["FieldStats"] = fields
	data["ExportCSVURL"] = fmt.Sprintf("/stats/export.csv?year=%d%s", year.ID, period)
	data["ExportXLSXURL"] = fmt.Sprintf("/stats/export.xlsx?year=%d%s", year.ID, period)
	data["From"] = sanitizeQueryParam(r.URL.Query().Get("from"), maxNameLen)
	data["To"] = sanitizeQueryParam(r.URL.Query().Get("to"), maxNameLen)
	data["Period"] = period
	var marginTotal decimal.Decimal
	var hasMargin, hasEstimate bool
	for _, m := range machineUsage {
		hasEstimate = hasEstimate || m.Estimated
		if m.HasMargin() {
			hasMargin = true
			marginTotal = marginTotal.Add(m.Margin)
		}
	}
	data["HasMachineMargin"] = hasMargin
	data["HasMachineEstimate"] = hasEstimate
	data["MachineMarginTotal"] = marginTotal

	data["PeriodActive"] = periodActive
	// Year-over-year comparison with the previous billing year (whole years, so
	// skipped while a period filter is active — see above).
	if prev, err := s.store.PreviousBillingYear(r.Context(), year.Year); err == nil && !periodActive {
		prevEntries, err := s.store.ListEntriesByYear(r.Context(), prev.ID)
		if err != nil {
			s.serverError(w, "stats: previous year", err)
			return
		}
		var pc, ph decimal.Decimal
		for _, e := range prevEntries {
			if e.Voided {
				continue
			}
			pc = pc.Add(e.Cost)
			ph = ph.Add(e.Hours)
		}
		diff := totalCost.Sub(pc).Round(2)
		data["PrevYear"] = prev.Year
		data["PrevCost"] = pc
		data["PrevHours"] = ph
		data["RevPair"] = makeBarPair(pc, totalCost, prev.Year, year.Year, web.Money)
		data["HoursPair"] = makeBarPair(ph, totalHours, prev.Year, year.Year, func(v decimal.Decimal) string { return web.Num(v) + " h" })
		data["DiffCost"] = diff
		// Sign as booleans: templates must not compare a decimal to a float.
		data["DiffUp"] = diff.IsPositive()
		data["DiffDown"] = diff.IsNegative()
		if !pc.IsZero() {
			pct := totalCost.Sub(pc).Div(pc).Mul(decimal.NewFromInt(100)).Round(2)
			data["DiffPct"] = pct
			data["DiffPctUp"] = pct.IsPositive()
		}
	}

	s.render(w, r, "stats", data)
}

// statsPeriodQuery re-encodes the active period so drilldown links and the CSV
// export show exactly what the chart counted.
func statsPeriodQuery(r *http.Request) string {
	v := url.Values{}
	for _, k := range []string{"from", "to"} {
		if s := sanitizeQueryParam(r.URL.Query().Get(k), maxNameLen); s != "" {
			v.Set(k, s)
		}
	}
	if len(v) == 0 {
		return ""
	}
	return "&" + v.Encode()
}

// handleStatsExport streams the year's aggregations as one CSV — the figures
// the charts show, in a form a spreadsheet or a tax adviser can use.
func (s *Server) handleStatsExport(w http.ResponseWriter, r *http.Request) {
	year, ok := s.resolveYear(w, r)
	if !ok {
		return
	}
	entries, err := s.store.ListEntriesByYear(r.Context(), year.ID)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	from, to := parseDay(r.URL.Query().Get("from")), parseDay(r.URL.Query().Get("to"))
	if !from.IsZero() || !to.IsZero() {
		entries = filterPeriodDays(entries, from, to) // day-based; see handleStats
	}
	names := map[int64]string{}
	if ns, err := s.store.ListNeighbors(r.Context()); err == nil {
		for _, n := range ns {
			names[n.ID] = n.Name
		}
	}
	byNeighbor := aggregate(entries, func(e models.Entry) string { return names[e.NeighborID] })
	byTask := aggregate(entries, func(e models.Entry) string {
		if e.TaskLabel == "" {
			return "Ohne Tätigkeit"
		}
		return e.TaskLabel
	})
	byTractor := aggregate(entries, func(e models.Entry) string { return e.TractorLabel })
	machines, err := s.store.MachineUsageForYear(r.Context(), year.ID, from, to)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	units, err := s.store.UnitMetricsForYear(r.Context(), year.ID, from, to)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}
	fields, err := s.store.FieldStatsForYear(r.Context(), year.ID, nil, from, to)
	if err != nil {
		s.serverError(w, r.URL.Path, err)
		return
	}

	t := exportTable{sheet: fmt.Sprintf("Statistik %d", year.Year),
		header: []string{"Auswertung", "Bezeichnung", "Einheit", "Menge", "Stunden", "Betrag (€)", "je Einheit (€)"}}
	// Free text (neighbor, task, machine names) is neutralized in CSV and an
	// inline string in XLSX, like every other export; amounts stay numbers.
	empty := cellEmpty()
	writeAgg := func(section string, rows []aggRow) {
		for _, row := range rows {
			t.add(cellLabel(section), cellText(row.Label), empty, empty, cellNumber(row.Hours), cellMoney(row.Cost), empty)
		}
	}
	writeAgg("Nachbar", byNeighbor)
	writeAgg("Tätigkeit", byTask)
	writeAgg("Traktor", byTractor)
	for _, m := range machines {
		section := "Maschine · historischer Snapshot"
		marginSection := "Maschine · Deckungsbeitrag · historischer Snapshot"
		if m.Estimated {
			section = "Maschine · enthält Altbestandsschätzung zu aktuellen Sätzen"
			marginSection = "Maschine · Deckungsbeitrag · enthält Altbestandsschätzung zu aktuellen Sätzen"
		}
		t.add(cellLabel(section), cellText(m.Name), cellLabel("h"), cellNumber(m.Hours), cellNumber(m.Hours),
			cellMoney(m.Revenue), cellMoney(m.Rate))
		if m.HasMargin() {
			t.add(cellLabel(marginSection), cellText(m.Name), cellLabel("h"), cellNumber(m.Hours), empty,
				cellMoney(m.Margin), cellMoney(m.SelfCost))
		}
	}
	for _, u := range units {
		t.add(cellLabel("Kennzahl"), cellText(u.Task), cellText(u.Unit), cellNumber(u.Quantity), empty,
			cellMoney(u.Cost), cellMoney(u.PerUnit))
	}
	for _, f := range fields {
		perHa := empty
		if f.AreaHa.IsPositive() {
			perHa = cellMoney(f.PerHa())
		}
		t.add(cellLabel("Feld"), cellText(f.NeighborName+" · "+f.Label), cellLabel("ha"), cellNumber(f.AreaHa), cellNumber(f.Hours),
			cellMoney(f.Cost), perHa)
	}
	s.writeAuditedExport(w, r, fmt.Sprintf("statistik-%d", year.Year), t)
}
