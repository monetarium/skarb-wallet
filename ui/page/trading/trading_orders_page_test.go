package trading

import (
	"errors"
	"image"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gioui.org/font"
	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

type fakeMyOrders struct {
	fakeRepair
	mu         sync.Mutex
	stopped    bool // trading is not running
	open, past []libwallet.TradingOrder
	err        error
	pastReads  int
	noteReads  []string
	notes      libwallet.OrderNotes
	watching   map[string]func()
	canceled   []string
	unloaded   []string // set before the page reads
	cancel     func() error
}

func (f *fakeMyOrders) TradingRunning() bool { f.mu.Lock(); defer f.mu.Unlock(); return !f.stopped }

func (f *fakeMyOrders) TradingUnloadedCoins() []string { return f.unloaded }

func (f *fakeMyOrders) TradingOpenOrders() ([]libwallet.TradingOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.open, f.err
}

func (f *fakeMyOrders) TradingPastOrders() ([]libwallet.TradingOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pastReads++
	return f.past, f.err
}

func (f *fakeMyOrders) TradingOrderNotes(id string) (libwallet.OrderNotes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noteReads = append(f.noteReads, id)
	return f.notes, nil
}

func (f *fakeMyOrders) WatchTradingOrderNotes(id string, changed func()) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watching[id] = changed
	return func() { f.mu.Lock(); defer f.mu.Unlock(); delete(f.watching, id) }, nil
}

func (f *fakeMyOrders) TradingCancelOrder(id string) error {
	f.mu.Lock()
	f.canceled = append(f.canceled, id)
	cancel := f.cancel
	f.mu.Unlock()
	if cancel != nil {
		return cancel()
	}
	return nil
}

// noteState is how many times notes were read, and the orders watched.
func (f *fakeMyOrders) noteState() (reads int, watched []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.watching {
		watched = append(watched, id)
	}
	slices.Sort(watched)
	return len(f.noteReads), watched
}

// myOrders are an order of each status, with matches of each side.
func myOrders() (open, past []libwallet.TradingOrder) {
	at := time.Now().Add(-90 * time.Minute)
	order := func(id string, s libwallet.OrderStatus, ms ...libwallet.TradingMatch) libwallet.TradingOrder {
		return libwallet.TradingOrder{ID: id, Base: "VAR", Quote: "BTC", Rate: 123, Qty: 600e8, Placed: at, Filled: "33.3", Settled: "0.0", Status: s, Matches: ms}
	}
	later := time.Now().Add(5 * time.Hour)
	settling := order("settling", libwallet.OrderExecuted,
		libwallet.TradingMatch{ID: "aaaaaaaaaa", Maker: true, Active: true, Rate: 123, Qty: 200e8, RedeemBy: later, RefundFrom: later, Swap: "tx1"},
		libwallet.TradingMatch{ID: "bbbbbbbbbb", Active: true, Revoked: true, Rate: 123, Qty: 200e8, RedeemBy: later, CounterSwap: "tx2"})
	settling.Settling = true
	sell := order("sell", libwallet.OrderBooked)
	sell.Sell = true
	open = []libwallet.TradingOrder{order("pending", libwallet.OrderPending), order("booked", libwallet.OrderBooked), sell, order("canceling", libwallet.OrderCanceling), settling}
	past = []libwallet.TradingOrder{order("nomatch", libwallet.OrderNoMatch), order("canceled", libwallet.OrderCanceled), order("revoked", libwallet.OrderRevoked), order("executed", libwallet.OrderExecuted)}
	return open, past
}

func ordersPage(t *testing.T, f *fakeMyOrders) *OrdersPage {
	t.Helper()
	f.watching = make(map[string]func())
	pg := newOrdersPage(marketsPage(t, formMarkets()).Load, f)
	pg.tick = time.Hour
	return pg
}

func ordersFrame(pg *OrdersPage) { pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)}) }

// TestOrdersPageCancel: a booked order alone has a cancel, asked for once
// until core answers; a refusal shows.
func TestOrdersPageCancel(t *testing.T) {
	f := &fakeMyOrders{}
	f.open, _ = myOrders()
	answer := make(chan error)
	f.cancel = func() error { return <-answer }
	pg := ordersPage(t, f)
	pg.refresh()
	asked := func() []string { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.canceled) }
	for range 2 {
		for _, o := range f.open {
			pg.cancelButton(o.ID).Click()
		}
		ordersFrame(pg)
		waitFor(t, "no cancel", func() bool { return len(asked()) >= 2 })
	}
	got := asked()
	slices.Sort(got)
	if !slices.Equal(got, []string{"booked", "sell"}) {
		t.Fatalf("canceled %q", got)
	}
	answer <- errors.New("no")
	answer <- nil
	waitFor(t, "the answers do not land", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return len(pg.canceling) == 0 && pg.cancelErr == "no"
	})
	defer pg.OnNavigatedFrom()
	if got := drawnText(pg, 900); !slices.Contains(got, "no") {
		t.Errorf("the refusal is not drawn: %q", got)
	}
	pg.cancelButton("booked").Click()
	ordersFrame(pg)
	waitFor(t, "no second try after a refusal", func() bool { return len(asked()) == 3 })
	answer <- nil
}

// TestOrdersPageNotes: an order's notes are read once as it opens and once on
// each new one, not by the page's ticks or frames; their feed ends with the
// order closed or the page left, and is back with the page.
func TestOrdersPageNotes(t *testing.T) {
	f := &fakeMyOrders{}
	f.open, _ = myOrders()
	pg := ordersPage(t, f)
	pg.refresh()
	state := func(what string, reads int, watched ...string) {
		t.Helper()
		waitFor(t, what, func() bool {
			n, w := f.noteState()
			return n == reads && slices.Equal(w, watched)
		})
	}
	click := func(id string) { pg.rowClick(id).Click(); ordersFrame(pg) }
	click("booked")
	state("opened", 1, "booked")
	for range 3 {
		pg.refresh()
		ordersFrame(pg)
	}
	state("ticks and frames", 1, "booked")
	f.mu.Lock()
	changed := f.watching["booked"]
	f.notes = libwallet.OrderNotes{{Topic: libwallet.NoteAuditRefused, Time: time.Now()}}
	f.mu.Unlock()
	changed()
	state("a new note", 2, "booked")
	if len(pg.notes) != 1 {
		t.Errorf("the new note is not kept: %v", pg.notes)
	}

	click("settling")
	state("another opened", 3, "settling")
	changed() // of the order closed, already on its way
	pg.mu.Lock()
	pg.notes = nil
	pg.mu.Unlock()
	changed()
	if len(pg.notes) != 0 {
		t.Error("a note read for the order closed shows on the one opened")
	}
	reads, _ := f.noteState()
	click("settling")
	state("closed", reads)
	click("settling")
	state("opened again", reads+1, "settling")
	pg.OnNavigatedFrom()
	state("page left", reads+1)
	pg.show()
	state("page back", reads+2, "settling")
	pg.OnNavigatedFrom()
	state("page left again", reads+2)
}

// TestOrdersPageOnHold: a coin whose wallet did not load is named above both
// lists, so none stands alone as empty; an order whose wallet did not open says
// so under its row, and only that one.
func TestOrdersPageOnHold(t *testing.T) {
	const btc = "The BTC wallet for trading did not open, so orders and swaps with BTC are on hold. Restart Skarb to try again."
	ltc := strings.ReplaceAll(btc, "BTC", "LTC")
	count := func(pg *OrdersPage, line string) (n int) {
		for _, s := range drawnText(pg, 2000) {
			if s == line {
				n++
			}
		}
		return n
	}
	f := &fakeMyOrders{unloaded: []string{"BTC"}}
	pg := ordersPage(t, f)
	pg.refresh()
	if got := drawnText(pg, 2000); count(pg, btc) != 1 || !slices.Contains(got, "No open orders") {
		t.Errorf("no order, BTC not loaded: %q", got)
	}
	pg.history = true
	pg.refresh()
	if count(pg, btc) != 1 {
		t.Errorf("History, BTC not loaded: %q", drawnText(pg, 2000))
	}

	f = &fakeMyOrders{open: []libwallet.TradingOrder{
		{ID: "a", Base: "VAR", Quote: "LTC", Status: libwallet.OrderExecuted, Settling: true, OnHold: "LTC"},
		{ID: "b", Base: "VAR", Quote: "BTC", Status: libwallet.OrderBooked},
	}}
	pg = ordersPage(t, f)
	pg.refresh()
	named := 0 // of any coin, or none
	for _, s := range drawnText(pg, 2000) {
		if strings.Contains(s, "wallet for trading did not open") {
			named++
		}
	}
	if n := count(pg, ltc); n != 1 || named != 1 {
		t.Errorf("one order on hold: %d lines in %q", n, drawnText(pg, 2000))
	}
	pg.opened = "a"
	if n := count(pg, ltc); n != 1 {
		t.Errorf("it opened: %d lines, want one", n)
	}

	pg = ordersPage(t, &fakeMyOrders{err: errors.New("no"), unloaded: []string{"BTC"}})
	pg.refresh()
	if count(pg, btc) != 1 {
		t.Errorf("the orders not read, BTC not loaded: %q", drawnText(pg, 2000))
	}
}

// TestOrdersPageNarrow: at any width and in both languages every figure of an
// order, its status and a booked one's Cancel are on the screen.
func TestOrdersPageNarrow(t *testing.T) {
	defer values.SetUserLanguage(values.DefaultLanguage)
	f := &fakeMyOrders{open: []libwallet.TradingOrder{
		{ID: "a", Base: "VAR", Quote: "BTC", Status: libwallet.OrderBooked, Rate: 123, Qty: 600e8, Filled: "33.3", Settled: "11.1", Placed: time.Now()},
		{ID: "b", Base: "VAR", Quote: "BTC", Status: libwallet.OrderExecuted, Settling: true, Rate: 124, Qty: 800e8, Filled: "66.6", Settled: "22.2", Placed: time.Now()},
	}}
	for _, lang := range []string{localizable.ENGLISH, localizable.UKRAINIAN} {
		values.SetUserLanguage(lang)
		pg := ordersPage(t, f)
		pg.refresh()
		for _, width := range []int{int(values.MobileAppWidth), 440, 560, 640, 760, 1100} {
			r, ops := new(input.Router), new(op.Ops)
			gtx := layout.Context{Ops: ops, Source: r.Source(), Constraints: layout.Exact(image.Pt(width, 1200))}
			pg.Layout(gtx)
			r.Frame(ops)
			gtx.Ops = new(op.Ops)
			cancel := widthOf(gtx, pg.Theme.Body2(values.String(values.StrCancel)).Layout)
			var drawn []string
			for _, n := range r.AppendSemantics(nil) {
				if l := n.Desc.Label; l == "" || l == values.String(values.StrOpenOrdersTab) || l == values.String(values.StrHistory) {
					continue // a tab's label has no width of its own
				}
				drawn = append(drawn, n.Desc.Label)
				b := n.Desc.Bounds // of the room given to the text
				if n.Desc.Label == values.String(values.StrCancel) && b.Dx() >= cancel {
					b.Max.X = b.Min.X + cancel
				}
				if b.Min.X < 24 || b.Max.X > width-24 || b.Dx() < 15 { // past the page's padding, or squeezed
					t.Errorf("%s, %d wide: %q at %d to %d", lang, width, n.Desc.Label, b.Min.X, b.Max.X)
				}
			}
			all := strings.Join(drawn, "|")
			if n := strings.Count(all, values.String(values.StrCancel)); n != 1 {
				t.Errorf("%s, %d wide: %d Cancel buttons", lang, width, n)
			}
			if figures := orderCells(&f.open[0], time.Now()); width < 440 {
				for _, i := range []int{5, 6} {
					if want := values.String(orderHeads[i]) + " " + figures[i]; !strings.Contains(all, want) {
						t.Errorf("%s, %d wide: no %q in %q", lang, width, want, drawn)
					}
				}
			}
			for _, want := range append(append(orderCells(&f.open[0], time.Now()), orderCells(&f.open[1], time.Now())...), values.String(values.StrCancel)) {
				if !strings.Contains(all, want) {
					t.Errorf("%s, %d wide: no %q in %q", lang, width, want, drawn)
				}
			}
		}
	}
}

// TestOrderColumns: no word of a row is wider than its column at any width.
func TestOrderColumns(t *testing.T) {
	defer values.SetUserLanguage(values.DefaultLanguage)
	now := time.Now()
	for _, lang := range []string{localizable.ENGLISH, localizable.UKRAINIAN} {
		values.SetUserLanguage(lang)
		pg := ordersPage(t, &fakeMyOrders{})
		for _, width := range []int{int(values.MobileAppWidth) - 48, 392, 512, 592, 712, 1052} {
			gtx := layout.Context{Ops: new(op.Ops), Constraints: layout.Exact(image.Pt(width, 1200))}
			widths := pg.columns(gtx)
			for _, age := range []time.Duration{0, 59 * time.Minute, 23*time.Hour + 59*time.Minute, 365*24*time.Hour + 23*time.Hour} {
				o := libwallet.TradingOrder{Base: "VAR", Quote: "BTC", Sell: true, Immediate: true, Rate: 123, Qty: 600e8, Filled: "33.3", Settled: "11.1", Placed: now.Add(-age)}
				for i, text := range orderCells(&o, now)[:min(len(widths), len(orderHeads))] {
					for _, word := range strings.Fields(strings.ReplaceAll(text, "/", "/ ")) {
						l := pg.Theme.Body2(word)
						if i == 0 {
							l.Font.Weight = font.SemiBold
						}
						if w := widthOf(gtx, l.Layout); w > widths[i]-8 {
							t.Errorf("%s, %d wide: %q is %d wide in a column of %d", lang, width, word, w, widths[i]-8)
						}
					}
				}
			}
		}
	}
}

// TestOrdersPageHistory: History is read when it is shown, and again when an
// open order goes, not on each tick; a failed read keeps what was read.
func TestOrdersPageHistory(t *testing.T) {
	f := &fakeMyOrders{}
	f.open, f.past = myOrders()
	pg := ordersPage(t, f)
	reads := func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.pastReads }
	pg.refresh()
	if reads() != 0 {
		t.Error("read under Open orders")
	}
	pg.tab.SetSelectedSegment(values.StrHistory)
	ordersFrame(pg)
	pg.refresh()
	pg.refresh()
	if reads() != 1 || len(pg.shownOrders()) != len(f.past) {
		t.Errorf("shown: read %d times, %d orders", reads(), len(pg.shownOrders()))
	}
	f.mu.Lock()
	f.open = f.open[1:]
	f.mu.Unlock()
	pg.refresh()
	if reads() != 2 {
		t.Errorf("an open order gone: read %d times, want 2", reads())
	}
	f.mu.Lock()
	f.err, f.open, f.past = errors.New("no"), nil, nil
	f.mu.Unlock()
	pg.refresh()
	if pg.err == nil || len(pg.past) == 0 || len(pg.open) == 0 || !pg.running {
		t.Errorf("a failed read: error %v, %d past, %d open, running %v", pg.err, len(pg.past), len(pg.open), pg.running)
	}
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	pg.refresh()
	if pg.running || pg.err != nil {
		t.Errorf("trading stopped: running %v, error %v", pg.running, pg.err)
	}
}

// TestOrdersPageEmpty: a tab says it has no orders only once they were read.
func TestOrdersPageEmpty(t *testing.T) {
	f := &fakeMyOrders{err: errors.New("no")}
	pg := ordersPage(t, f)
	check := func(when, want string) {
		t.Helper()
		pg.mu.Lock()
		defer pg.mu.Unlock()
		if got := pg.emptyText(); got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}
	for _, c := range []struct{ tab, want string }{
		{values.StrOpenOrdersTab, values.StrNoOpenOrders}, {values.StrHistory, values.StrNoPastOrders},
	} {
		f.mu.Lock()
		f.err = errors.New("no")
		f.mu.Unlock()
		pg.tab.SetSelectedSegment(c.tab)
		ordersFrame(pg)
		check(c.tab+", not read", "")
		pg.refresh()
		check(c.tab+", a failed read", "")
		f.mu.Lock()
		f.err = nil
		f.mu.Unlock()
		pg.refresh()
		check(c.tab+", read", c.want)
	}
}

// TestOrderRows: an order's row in both languages.
func TestOrderRows(t *testing.T) {
	open, past := myOrders()
	now := open[0].Placed.Add(90 * time.Minute)
	status := func() (got []string) {
		for _, o := range append(slices.Clone(open), past...) {
			got = append(got, statusText(&o))
		}
		booked := open[1]
		booked.Settling = true
		canceling := open[3]
		canceling.Settling = true
		return append(got, statusText(&booked), statusText(&canceling))
	}
	if got, want := orderCells(&open[1], now), []string{"Limit buy", "VAR/BTC", "1h 30m", "0.00000123 BTC", "600 VAR", "33.3%", "0.0%", "Booked"}; !slices.Equal(got, want) {
		t.Errorf("row %q, want %q", got, want)
	}
	if got, want := status(), []string{"Pending", "Booked", "Booked", "Canceling", "Settling", "No match", "Canceled", "Revoked", "Executed", "Booked / Settling", "Canceling / Settling"}; !slices.Equal(got, want) {
		t.Errorf("statuses %q, want %q", got, want)
	}
	now1 := open[2]
	now1.Immediate = true
	if got := orderCells(&now1, now)[0]; got != "Limit sell (immediate)" {
		t.Errorf("an immediate sell: %q", got)
	}
	for d, want := range map[time.Duration]string{-time.Minute: "0m", 59 * time.Minute: "59m", time.Hour: "1h 0m", 49*time.Hour + time.Minute: "2d 1h"} {
		if got := ageText(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
	values.SetUserLanguage(localizable.UKRAINIAN)
	defer values.SetUserLanguage(values.DefaultLanguage)
	if got := orderCells(&open[1], now); got[2] != "1 год 30 хв" || got[5] != "33,3%" || got[7] != "У книзі" {
		t.Errorf("in Ukrainian: %q", got)
	}
}

// TestColumnWidths: a column gets no less than its longest word, taken from the
// others' shares; with no room for all the words each still gets its own.
func TestColumnWidths(t *testing.T) {
	for _, c := range []struct {
		width int
		least []int
		want  []int
	}{
		{400, []int{50, 50, 50}, []int{100, 100, 200}},
		{400, []int{160, 50, 50}, []int{160, 80, 160}},
		{400, []int{160, 90, 50}, []int{160, 90, 150}},
		{100, []int{60, 60, 60}, []int{60, 60, 60}},
	} {
		if got := columnWidths(c.width, []float32{1, 1, 2}, c.least); !slices.Equal(got, c.want) {
			t.Errorf("%d for %v: %v, want %v", c.width, c.least, got, c.want)
		}
	}
	for i, texts := range orderWords() {
		if len(texts) == 0 || slices.Contains(texts, "") {
			t.Errorf("column %d: %q", i, texts)
		}
	}
}

// TestMatchRows: a match's words by side, its times, its transactions, and
// that every state and every line has a text.
func TestMatchRows(t *testing.T) {
	open, _ := myOrders()
	o := &open[4]
	path := func(m libwallet.TradingMatch) (got []string) {
		for _, s := range matchPath(&m) {
			text, _ := stateText(s, "BTC")
			got = append(got, text)
		}
		return got
	}
	if got, want := path(libwallet.TradingMatch{Maker: true}), []string{"Matched", "Your swap sent", "Their swap sent", "You redeemed", "Redeem confirmed"}; !slices.Equal(got, want) {
		t.Errorf("maker: %q, want %q", got, want)
	}
	if got := path(libwallet.TradingMatch{Maker: true, CounterRedeem: "tx"}); len(got) != 6 || got[4] != "Complete" {
		t.Errorf("maker, their redeem on record: %q", got)
	}
	if got, want := path(libwallet.TradingMatch{}), []string{"Matched", "Their swap sent", "Your swap sent", "They redeemed", "You redeemed", "Redeem confirmed"}; !slices.Equal(got, want) {
		t.Errorf("taker: %q, want %q", got, want)
	}

	m := &o.Matches[0]
	at := m.RedeemBy.Local().Format("2006-01-02 15:04")
	want := [][2]string{{"Role", "Maker"}, {"Quantity", "200 VAR"}, {"Rate", "0.00000123 BTC"}, {"Redeem by", at}, {"Your refund from", at}}
	if got := matchFacts(o, m, time.Now()); !reflect.DeepEqual(got, want) {
		t.Errorf("facts %q, want %q", got, want)
	}
	if got := matchFacts(o, m, m.RedeemBy.Add(time.Minute)); len(got) != 4 || got[3][0] != "Your refund from" {
		t.Errorf("past the redeem deadline: %q", got)
	}
	if got := matchTxs(m); len(got) != 5 || got[0] != [2]string{"Your swap", "tx1"} || got[1][1] != noFigure {
		t.Errorf("transactions %q", got)
	}
	if swapCoin(&open[1]) != "BTC" || swapCoin(&open[2]) != "VAR" {
		t.Error("a buy swaps the quote coin, a sell the base")
	}

	// Core's times can be in UTC; the page shows the user's.
	func() {
		defer func(l *time.Location) { time.Local = l }(time.Local)
		time.Local = time.FixedZone("UTC+3", 3*3600)
		utc := *m
		utc.RedeemBy = time.Date(2100, 12, 8, 14, 0, 0, 0, time.UTC)
		if got := matchFacts(o, &utc, time.Now())[3]; got != [2]string{"Redeem by", "2100-12-08 17:00"} {
			t.Errorf("14:00 UTC at UTC+3: %q", got)
		}
	}()

	for s, want := range map[libwallet.MatchState]string{
		libwallet.MatchMatched: "Matched", libwallet.MatchYourSwap: "Your swap sent", libwallet.MatchTheirSwap: "Their swap sent",
		libwallet.MatchTheyRedeemed: "They redeemed", libwallet.MatchYouRedeemed: "You redeemed", libwallet.MatchComplete: "Complete",
		libwallet.MatchRedeemConfirmed: "Redeem confirmed", libwallet.MatchRefundSent: "Refund sent, waiting for confirmation",
		libwallet.MatchRefunded: "Refunded", libwallet.MatchRevoked: "Revoked",
		libwallet.MatchRefundNotConfirmed: "Refund not confirmed. Check your LTC wallet.",
		libwallet.MatchSwapRefunded:       "The counterparty refunded their swap before you redeemed it.",
	} {
		alarm := s == libwallet.MatchRefundNotConfirmed || s == libwallet.MatchSwapRefunded
		if got, warn := stateText(s, "LTC"); got != want || warn != alarm {
			t.Errorf("state %v: %q, warn %v", s, got, warn)
		}
	}
	for topic, want := range map[libwallet.OrderTopic]string{
		libwallet.NoteSwapSpent:          "Your swap is already spent. Check your LTC wallet.",
		libwallet.NoteRefundFailure:      "The refund failed. Keep Skarb running: it tries again by itself.",
		libwallet.NoteAuditRefused:       "The counterparty's swap failed the check, so Skarb stopped the exchange.",
		libwallet.NoteMatchRefused:       "A match was refused: it did not fit the order, or this computer's clock is wrong.",
		libwallet.NoteRedemptionError:    "Skarb could not redeem the counterparty's swap yet. Keep Skarb running and online: it tries again by itself. After the “Redeem by” time you can lose these coins.",
		libwallet.NoteSwapSendError:      "Your swap could not be sent. Keep Skarb running and online. If it is not sent in time, the match fails and your VARDEX account can get a strike.",
		libwallet.MatchSwapUnsent:        "The match failed, and it is not known if your swap was sent. Once its refund time has passed and the LTC wallet has synced, Skarb gives your coins back. The order can stay open for up to 15 days after that time.",
		libwallet.NoteMatchRecoveryError: "Skarb could not check the counterparty's swap after the restart, so this swap is on hold. Left too long, it can lose coins. Restart Skarb to try again.",
	} {
		if got := noteText(topic, "LTC"); got != want {
			t.Errorf("%v: %q", topic, got)
		}
	}

	for _, lang := range []string{localizable.ENGLISH, localizable.UKRAINIAN} {
		values.SetUserLanguage(lang)
		seen := make(map[string]bool)
		for s := libwallet.MatchMatched; s <= libwallet.MatchRevoked; s++ {
			if text, _ := stateText(s, "BTC"); text == "" || seen[text] {
				t.Errorf("%s: state %v reads %q", lang, s, text)
			} else {
				seen[text] = true
			}
		}
		for _, topic := range []libwallet.OrderTopic{libwallet.NoteSwapSpent, libwallet.NoteRefundFailure, libwallet.NoteAuditRefused, libwallet.NoteMatchRefused,
			libwallet.NoteRedemptionError, libwallet.NoteSwapSendError, libwallet.MatchSwapUnsent, libwallet.NoteMatchRecoveryError} {
			if text := noteText(topic, "BTC"); text == "" || seen[text] {
				t.Errorf("%s: %v reads %q", lang, topic, text)
			}
		}
	}
	if got := values.StringF(values.StrMatchOf, 1, 3); got != "Угода 1 з 3" {
		t.Errorf("a match's heading: %q", got)
	}
	values.SetUserLanguage(values.DefaultLanguage)
}

// TestOrderOpened: an order opened shows, in the coin of the user's swap, the
// lines its notes give, every match with its times and, on the match a note
// names, that state.
func TestOrderOpened(t *testing.T) {
	past, later := time.Now().Add(-time.Hour), time.Now().Add(5*time.Hour)
	redeems := libwallet.TradingMatch{ID: "cccccccccc", Active: true, Rate: 123, Qty: 200e8, CounterSwap: "c", RedeemBy: later}
	refund := libwallet.TradingMatch{ID: "aaaaaaaaaa", Revoked: true, Rate: 123, Qty: 200e8, Swap: "s", Refund: "refund:1", RefundFrom: past}
	waits := libwallet.TradingMatch{ID: "bbbbbbbbbb", Active: true, Revoked: true, Rate: 123, Qty: 200e8, Swap: "s", RefundFrom: past}
	const unconfirmed, failed = "Refund not confirmed. Check your BTC wallet.", "The refund failed. Keep Skarb running: it tries again by itself."
	f := &fakeMyOrders{open: []libwallet.TradingOrder{{ID: "one", Base: "VAR", Quote: "BTC", Rate: 123, Qty: 600e8, Matches: []libwallet.TradingMatch{redeems, refund, waits}}}}
	pg := ordersPage(t, f)
	defer pg.OnNavigatedFrom()
	pg.refresh()
	drawn := func() []string { ordersFrame(pg); return drawnText(pg, 900) }
	drawn()
	pg.rowClick("one").Click()
	if got := drawn(); slices.Contains(got, unconfirmed) || slices.Contains(got, failed) {
		t.Errorf("no notes: %q", got)
	} else if !inOrder(got, "MATCH 1 OF 3", "Redeem by", later.Local().Format("2006-01-02 15:04"), "MATCH 2 OF 3", "MATCH 3 OF 3") {
		t.Errorf("the matches and their times: %q", got)
	}
	waitFor(t, "not watched", func() bool { _, w := f.noteState(); return len(w) == 1 })
	f.mu.Lock()
	changed := f.watching["one"]
	f.notes = libwallet.OrderNotes{{Topic: libwallet.NoteRefundNotConfirmed, Text: "refund:1", Time: time.Now()}, {Topic: libwallet.NoteRefundFailure, Time: time.Now()}}
	f.mu.Unlock()
	changed()
	if got := drawn(); !slices.Contains(got, unconfirmed) || !slices.Contains(got, failed) {
		t.Errorf("with its notes: %q", got)
	}
}

// TestOrderOpenedUnsent: an opened order says what comes of a swap on record that
// is not known as sent, before the match fails and after, beside another match and
// with no note of core's.
func TestOrderOpenedUnsent(t *testing.T) {
	past, later := time.Now().Add(-time.Hour), time.Now().Add(5*time.Hour)
	const (
		trying = "Your swap could not be sent. Keep Skarb running and online. If it is not sent in time, the match fails and your VARDEX account can get a strike."
		failed = "The match failed, and it is not known if your swap was sent. Once its refund time has passed and the BTC wallet has synced, Skarb gives your coins back. The order can stay open for up to 15 days after that time."
	)
	sent := libwallet.TradingMatch{ID: "aaaaaaaaaa", Maker: true, Active: true, Rate: 123, Qty: 200e8, Swap: "s", RefundFrom: later}
	unsent := func(maker, revoked bool, from time.Time) libwallet.TradingMatch {
		m := libwallet.TradingMatch{ID: "bbbbbbbbbb", Maker: maker, Active: true, Revoked: revoked, Rate: 123, Qty: 200e8, Swap: "u", SwapUnsent: true, RefundFrom: from}
		if !maker {
			m.CounterSwap = "c"
		}
		return m
	}
	for _, c := range []struct {
		name         string
		m            libwallet.TradingMatch
		line, not    string
		refundFromOn bool
	}{
		{"maker's", unsent(true, false, later), trying, failed, true},
		{"taker's", unsent(false, false, later), trying, failed, true},
		{"maker's, failed", unsent(true, true, later), failed, trying, true},
		{"taker's, failed, past its refund time", unsent(false, true, past), failed, trying, false},
	} {
		f := &fakeMyOrders{open: []libwallet.TradingOrder{{ID: "one", Base: "VAR", Quote: "BTC", Rate: 123, Qty: 600e8, Matches: []libwallet.TradingMatch{sent, c.m}}}}
		pg := ordersPage(t, f)
		pg.refresh()
		drawn := func() []string { ordersFrame(pg); return drawnText(pg, 900) }
		if got := drawn(); slices.Contains(got, c.line) {
			t.Errorf("%s: the line before a click: %q", c.name, got)
		}
		pg.rowClick("one").Click()
		got := drawn()
		if !inOrder(got, c.line, "MATCH 1 OF 2", "MATCH 2 OF 2") || slices.Contains(got, c.not) {
			t.Errorf("%s: %q", c.name, got)
		}
		second := got[max(slices.Index(got, "MATCH 2 OF 2"), 0):]
		if slices.Contains(second, "Your refund from") != c.refundFromOn {
			t.Errorf("%s: a refund time %v, want %v: %q", c.name, !c.refundFromOn, c.refundFromOn, second)
		}
		pg.OnNavigatedFrom()
	}
}

// TestOrdersPageDraws draws the page in each state it has.
func TestOrdersPageDraws(t *testing.T) {
	size := image.Pt(900, 1000)
	open, past := myOrders()
	notes := libwallet.OrderNotes{{Topic: libwallet.NoteAuditRefused, Time: time.Now()}}
	for name, f := range map[string]*fakeMyOrders{
		"orders":  {open: open, past: past, notes: notes},
		"none":    {},
		"refused": {err: errors.New("no")},
	} {
		pg := ordersPage(t, f)
		pg.refresh()
		draw := func() {
			t.Helper()
			gtx := layout.Context{Ops: new(op.Ops), Source: new(input.Router).Source(), Constraints: layout.Exact(size)}
			pg.HandleUserInteractions(gtx)
			if d := pg.Layout(gtx); d.Size != size {
				t.Errorf("%s: drew %v", name, d.Size)
			}
		}
		draw()
		if pg.cancel == nil {
			t.Errorf("%s: drawn, but core is not read", name)
		}
		if name == "orders" {
			pg.rowClick("settling").Click()
			draw()
			waitFor(t, "no notes", func() bool { pg.mu.Lock(); defer pg.mu.Unlock(); return len(pg.notes) == 1 })
			draw()
		}
		pg.tab.SetSelectedSegment(values.StrHistory)
		draw()
		pg.refresh()
		draw()
		pg.OnNavigatedFrom()
	}
}
