package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/converter"
	"github.com/atomicdeploy/patris-export/pkg/datasource"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
	"github.com/atomicdeploy/patris-export/pkg/watcher"
)

const nativeOrderSourceRowLimit = 200000
const nativeOrderSourceByteLimit = 16 << 20

func nativePatrisOrderEnrollment(cfg *updateout.LifecycleStreamConfig) (scope nativePatrisOrderScope, enabled bool, err error) {
	if cfg == nil || cfg.NativeOrderBookSHA == "" && cfg.NativeOrderFiscalYear == "" {
		return scope, false, nil
	}
	year := cfg.NativeOrderFiscalYear
	y, parseErr := strconv.Atoi(year)
	if !cfg.Enabled || !validDiscoveryDigest(cfg.NativeOrderBookSHA) || len(year) != 4 ||
		parseErr != nil || y < 1300 || y > 1600 || strconv.Itoa(y) != year {
		return scope, false, errNativePatrisOrderCustody
	}
	return nativePatrisOrderScope{cfg.NativeOrderBookSHA,
		"sha256:" + lifecycleHash([]byte("patris-native-order-fiscal\x00"+cfg.NativeOrderBookSHA+"\x00"+year))}, true, nil
}

func nativePatrisOrderBook(primary string) (path, sha string, err error) {
	abs, err := filepath.Abs(primary)
	if err != nil || !strings.EqualFold(filepath.Base(abs), "kala.db") {
		return "", "", errNativePatrisOrderCustody
	}
	owned, err := filepath.EvalSymlinks(abs)
	if err != nil || !strings.EqualFold(owned, abs) {
		return "", "", errNativePatrisOrderCustody
	}
	dir := filepath.Dir(owned)
	path = filepath.Join(dir, "wraz.db")
	w, err := filepath.EvalSymlinks(path)
	if err != nil || !strings.EqualFold(w, path) {
		return "", "", errNativePatrisOrderCustody
	}
	return w, "sha256:" + lifecycleHash([]byte("patris-native-order-book\x00"+strings.ToLower(filepath.ToSlash(dir)))), nil
}

// StartWatching owns the registration and shutdown. This is a second path in
// the same OS watcher, not a second subscriber, process, polling loop, or
// catalog-trigger. Existing catalog configuration and callbacks are untouched.
func (s *Server) registerNativePatrisOrderWatch(fw *watcher.FileWatcher, primary string, debounce time.Duration) (string, error) {
	return s.registerNativePatrisOrderWatchWithReader(fw, primary, debounce, readNativePatrisOrderRows)
}

func (s *Server) registerNativePatrisOrderWatchWithReader(fw *watcher.FileWatcher, primary string, debounce time.Duration,
	read func(context.Context, string) ([]map[string]interface{}, error)) (string, error) {
	settings := s.Config().SendUpdates.LifecycleStream
	scope, enabled, err := nativePatrisOrderEnrollment(settings)
	if err != nil || !enabled {
		return "", err
	}
	path, book, err := nativePatrisOrderBook(primary)
	if err != nil || book != scope.BookSHA || s.sourceDeliveryOutbox == nil {
		return "", errNativePatrisOrderCustody
	}
	o := s.sourceDeliveryOutbox
	ctx := s.backgroundCtx
	if ctx == nil {
		ctx = context.Background()
	}
	observe := func() error {
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		rows, err := read(bounded, path)
		if err != nil {
			o.setNativeOrderWatchState("read_pending")
			return err
		}
		snapshot, err := projectNativePatrisOrderRows(scope, settings.NativeOrderFiscalYear, rows, time.Now().UTC())
		if err != nil {
			o.setNativeOrderWatchState("authority_pending")
			return err
		}
		o.mu.Lock()
		base := o.productCreations != nil && o.productCreations.state.NativeOrders == nil
		o.mu.Unlock()
		_, err = o.recordNativePatrisOrders(scope, snapshot, base)
		if err != nil {
			o.setNativeOrderWatchState("custody_pending")
			return err
		}
		o.setNativeOrderWatchState("ready")
		return err
	}
	// Register first to keep events that arrive during the initial local read.
	if err := fw.WatchEvents(path, func(watcher.Event) error { return observe() }, debounce); err != nil {
		return "", errNativePatrisOrderCustody
	}
	o.setNativeOrderWatchState("read_pending")
	return path, nil
}

func (o *sourceDeliveryOutbox) setNativeOrderWatchState(state string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.nativeOrderWatchState = state
	o.mu.Unlock()
}

func readNativePatrisOrderRows(ctx context.Context, path string) ([]map[string]interface{}, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() > nativeOrderSourceByteLimit {
		return nil, errNativePatrisOrderCustody
	}
	ds, err := datasource.NewDataSource(path, converter.DefaultCharMapping(), true)
	if err != nil {
		return nil, errNativePatrisOrderCustody
	}
	defer ds.Close()
	readable, ok := ds.(datasource.ContextDataSource)
	if !ok {
		return nil, errNativePatrisOrderCustody
	}
	rows, err := readable.GetRawRecordsContext(ctx)
	after, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !os.SameFile(before, after) ||
		before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) ||
		len(rows) == 0 || len(rows) > nativeOrderSourceRowLimit {
		return nil, errNativePatrisOrderCustody
	}
	return rows, nil
}

func nativeOrderScalar(x interface{}) string {
	switch v := x.(type) {
	case string:
		return strings.TrimSpace(v)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case uint64:
		return strconv.FormatUint(v, 10)
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
	case json.Number:
		return string(v)
	}
	return ""
}

func nativeOrderBookDay(raw string) string {
	s := strings.FieldsFunc(raw, func(r rune) bool { return r == '.' || r == '/' || r == '-' })
	if len(s) != 3 || len(s[0]) != 2 && len(s[0]) != 4 ||
		len(s[1]) < 1 || len(s[1]) > 2 || len(s[2]) < 1 || len(s[2]) > 2 {
		return ""
	}
	for _, part := range s {
		for _, r := range part {
			if r < '0' || r > '9' {
				return ""
			}
		}
	}
	y, _ := strconv.Atoi(s[0])
	m, _ := strconv.Atoi(s[1])
	d, _ := strconv.Atoi(s[2])
	if len(s[0]) == 2 {
		y += 1400
	}
	day := fmt.Sprintf("%04d-%02d-%02d", y, m, d)
	if !(nativePatrisOrderDocument{"1", "1", day}).valid() {
		return ""
	}
	return day
}

type nativeOrderSourceLine struct {
	Record   uint64
	Code     string
	Quantity string
}
type nativeOrderSourceGroup struct {
	doc          nativePatrisOrderDocument
	account      string // private grouping-only value; never serialized or emitted
	sales        []nativeOrderSourceLine
	firstRecord  uint64
	lastRecord   uint64
	firstRetired uint64
	lastRetired  uint64
	needsReview  bool
}

func projectNativePatrisOrderRows(scope nativePatrisOrderScope, year string, rows []map[string]interface{}, observed time.Time) (nativePatrisOrderSnapshot, error) {
	next := nativePatrisOrderSnapshot{Scope: scope, ObservedAt: observed}
	candidates := make(map[string]*nativeOrderSourceGroup)
	recnos := make(map[uint64]bool)
	for _, r := range rows {
		recno, err := strconv.ParseUint(nativeOrderScalar(r["Recno"]), 10, 64)
		if err != nil || recno == 0 || recnos[recno] {
			return nativePatrisOrderSnapshot{}, fmt.Errorf("%w: record_identity", errNativePatrisOrderCustody)
		}
		recnos[recno] = true
		next.HighRecord = max(next.HighRecord, recno)
		t := nativeOrderScalar(r["Noe"])
		if t != "1" && t != "-1" {
			continue
		}
		formal := nativeOrderScalar(r["Sanad_rasmi"])
		if formal == "" || formal == "0" {
			continue
		}
		day := nativeOrderBookDay(nativeOrderScalar(r["Dates"]))
		if day == "" {
			return nativePatrisOrderSnapshot{}, fmt.Errorf("%w: business_date", errNativePatrisOrderCustody)
		}
		if !strings.HasPrefix(day, year+"-") {
			continue
		}
		doc := nativePatrisOrderDocument{formal, nativeOrderScalar(r["Factor"]), day}
		account := nativeOrderScalar(r["Code_name"])
		if !doc.valid() || !nativeOrderNumber(account) {
			return nativePatrisOrderSnapshot{}, fmt.Errorf("%w: document_identity", errNativePatrisOrderCustody)
		}
		g := candidates[formal]
		if g == nil {
			g = &nativeOrderSourceGroup{doc: doc, account: account, firstRecord: recno}
			candidates[formal] = g
		}
		g.firstRecord, g.lastRecord = min(g.firstRecord, recno), max(g.lastRecord, recno)
		if g.doc != doc || g.account != account {
			g.needsReview = true
			continue
		}
		if t == "-1" {
			if g.firstRetired == 0 || recno < g.firstRetired {
				g.firstRetired = recno
			}
			g.lastRetired = max(g.lastRetired, recno)
			continue
		}
		code, quantity := nativeOrderScalar(r["Code_kala"]), nativeOrderScalar(r["Total"])
		value, err := strconv.ParseFloat(quantity, 64)
		if !nativeOrderProductCode(code) || err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
			g.needsReview = true
			continue
		}
		g.sales = append(g.sales, nativeOrderSourceLine{recno, code, quantity})
	}
	for _, g := range candidates {
		if g.needsReview {
			next.Candidates = append(next.Candidates, nativePatrisOrderCandidate{Document: g.doc, NativeType: "hold", FirstRecord: g.firstRecord, LastRecord: g.lastRecord})
			continue
		}
		if len(g.sales) == 0 {
			next.Candidates = append(next.Candidates, nativePatrisOrderCandidate{Document: g.doc, NativeType: "-1", FirstRecord: g.firstRetired, LastRecord: g.lastRetired, HasCorrection: true})
			continue
		}
		slices.SortFunc(g.sales, func(a, b nativeOrderSourceLine) int {
			if a.Record < b.Record {
				return -1
			}
			if a.Record > b.Record {
				return 1
			}
			return 0
		})
		// Commit only allowlisted per-line authority, not buyer information,
		// payment fields or vendor-dependent price meanings.
		raw, err := json.Marshal(g.sales)
		if err != nil {
			return nativePatrisOrderSnapshot{}, errNativePatrisOrderCustody
		}
		next.Candidates = append(next.Candidates, nativePatrisOrderCandidate{Document: g.doc, NativeType: "1",
			FirstRecord: g.sales[0].Record, LastRecord: g.sales[len(g.sales)-1].Record,
			Revision: "sha256:" + lifecycleHash(raw), HasCorrection: g.lastRetired != 0})
	}
	if len(next.Candidates) > nativePatrisOrderDocumentLimit {
		return nativePatrisOrderSnapshot{}, errNativePatrisOrderCustody
	}
	next.Complete = true
	return next, nil
}

func nativeOrderProductCode(code string) bool {
	if !validDiscoveryKey(code) || len(code) > 24 {
		return false
	}
	nonzero := false
	for _, digit := range code {
		if digit < '0' || digit > '9' {
			return false
		}
		nonzero = nonzero || digit != '0'
	}
	return nonzero
}
