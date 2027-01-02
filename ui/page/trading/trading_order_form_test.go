package trading

import (
	"errors"
	"fmt"
	"image"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gioui.org/io/input"
	"gioui.org/layout"
	"gioui.org/op"

	"github.com/monetarium/skarb-wallet/libwallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
	"github.com/monetarium/skarb-wallet/ui/values"
	"github.com/monetarium/skarb-wallet/ui/values/localizable"
)

// fakeOrders is libwallet to the order form and its dialog. A nil function
// answers at once with what the fields hold.
type fakeOrders struct {
	omu        sync.Mutex
	status     *libwallet.BondStatus // nil: an account that can trade
	wait       libwallet.WalletWait
	most       libwallet.MostLots
	statusRead func() // run at each read of the bond's status, if set
	mostAsks   int
	mostErr    error
	mostForm   libwallet.OrderForm   // the last question's
	mostSide   []libwallet.BookOrder // the last question's
	feeErr     error
	split      bool
	feesAsked  []libwallet.NewOrder
	hold       chan struct{} // holds back each fee answer, if set
	verifyErr  error
	placed     []libwallet.NewOrder
	placing    func() error
	noMatch    func()
}

func (f *fakeOrders) TradingBondStatus() (*libwallet.BondStatus, error) {
	if f.statusRead != nil {
		f.statusRead()
	}
	f.omu.Lock()
	defer f.omu.Unlock()
	if f.status == nil {
		return &libwallet.BondStatus{ServerKnown: true, Account: true, EffectiveTier: 1, Live: make([]libwallet.TradingBond, 1)}, nil
	}
	return f.status, nil
}

func (f *fakeOrders) TradingWalletsReady(*libwallet.TradingMarket) (libwallet.WalletWait, error) {
	return f.wait, nil
}

func (f *fakeOrders) TradingMostLots(_ *libwallet.TradingMarket, o libwallet.OrderForm, side []libwallet.BookOrder) (libwallet.MostLots, error) {
	f.omu.Lock()
	defer f.omu.Unlock()
	f.mostAsks++
	f.mostForm, f.mostSide = o, side
	return f.most, f.mostErr
}

func (f *fakeOrders) mostAsked() int {
	f.omu.Lock()
	defer f.omu.Unlock()
	return f.mostAsks
}

func (f *fakeOrders) TradingOrderFees(o libwallet.NewOrder) (libwallet.OrderFees, error) {
	f.omu.Lock()
	f.feesAsked = append(f.feesAsked, o)
	n, err, hold := len(f.feesAsked), f.feeErr, f.hold
	o.Split = f.split
	f.omu.Unlock()
	if hold != nil {
		<-hold
	}
	return libwallet.OrderFees{Order: o, Swap: uint64(n) * 100, SwapHigh: uint64(n) * 1000, Redeem: uint64(n) * 7}, err
}

func (f *fakeOrders) VerifyStartupPassphrase(string) error { return f.verifyErr }

func (f *fakeOrders) TradingPlaceOrder(o libwallet.NewOrder, _ string, noMatch func()) (string, error) {
	f.omu.Lock()
	f.placed, f.noMatch = append(f.placed, o), noMatch
	place := f.placing
	f.omu.Unlock()
	if place != nil {
		return "", place()
	}
	return "id", nil
}

func (f *fakeOrders) asks() int {
	f.omu.Lock()
	defer f.omu.Unlock()
	return len(f.feesAsked)
}

// formMarkets are the two markets with lots of 200 VAR, and asks and bids in
// the first one's book.
func formMarkets() *fakeMarkets {
	ms := twoMarkets()
	for i := range ms {
		ms[i].LotSize, ms[i].RateStep, ms[i].ParcelSize = 200e8, 1, 4
	}
	return &fakeMarkets{markets: ms, fakeOrders: fakeOrders{most: libwallet.MostLots{Lots: 5}}}
}

// formPage is the page shown with its market and book read.
func formPage(t *testing.T, f *fakeMarkets) (*MarketsPage, *modalWindow) {
	t.Helper()
	pg := marketsPage(t, f)
	win := new(modalWindow)
	pg.OnAttachedToNavigator(win)
	pg.tick = time.Hour
	pg.shown = true
	pg.cancel = func() {} // drawing it starts no reads of its own
	refreshed(pg)
	return pg, win
}

// formFrame runs the page's clicks and changes, as a frame does.
func formFrame(pg *MarketsPage) { pg.HandleUserInteractions(layout.Context{Ops: new(op.Ops)}) }

// formSettle runs frames until no question to core is out or due.
func formSettle(t *testing.T, pg *MarketsPage) {
	t.Helper()
	waitFor(t, "the form's question never answered", func() bool {
		formFrame(pg)
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return !pg.form.asking
	})
}

// setBook puts orders in the book shown and tells the page, as core does.
func (f *fakeMarkets) setBook(asks, bids []libwallet.BookOrder) {
	f.mu.Lock()
	b := f.books[len(f.books)-1]
	b.asks, b.bids = asks, bids
	f.mu.Unlock()
	b.changed()
}

func (pg *MarketsPage) feesShown() (swap uint64, failed string) {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if fees := pg.form.shownFees(); fees != nil {
		swap = fees.Swap
	}
	return swap, pg.form.failed
}

// TestLimitPrefill: the price the form starts from, and what does and does
// not touch it later.
func TestLimitPrefill(t *testing.T) {
	f := formMarkets()
	f.openErr = errors.New("not yet")
	pg, _ := formPage(t, f)
	price := func() string { formFrame(pg); return pg.form.price.Editor.Text() }
	want := func(what, text string) {
		t.Helper()
		if got := price(); got != text {
			t.Errorf("%s: %q, want %q", what, got, text)
		}
	}
	want("no book yet", "")
	f.openErr = nil
	pg.bookErr = nil
	pg.syncBook()
	want("a buy", "0.00000020")
	f.setBook([]libwallet.BookOrder{{Rate: 124, Qty: 200e8}}, []libwallet.BookOrder{{Rate: 120, Qty: 200e8}})
	want("a buy, a book update", "0.00000020")
	pg.OnNavigatedFrom()
	pg.syncBook()
	pg.show()
	defer pg.stop()
	waitFor(t, "no book after the return", func() bool {
		pg.mu.Lock()
		defer pg.mu.Unlock()
		return pg.hasBook
	})
	f.setBook([]libwallet.BookOrder{{Rate: 125, Qty: 200e8}}, []libwallet.BookOrder{{Rate: 120, Qty: 200e8}})
	want("shown again", "0.00000125")
	f.setBook([]libwallet.BookOrder{{Rate: 126, Qty: 200e8}}, nil)
	want("a book update", "0.00000125")

	pg.form.side.SetSelectedSegment(values.StrSell)
	want("a sell, no bids: the last trade's", "0.00002000")
	f.setBook([]libwallet.BookOrder{{Rate: 126, Qty: 200e8}}, []libwallet.BookOrder{{Rate: 119, Qty: 200e8}})
	want("a bid later", "0.00002000")
	pg.form.side.SetSelectedSegment(values.StrBuy)
	want("a buy again", "0.00000126")
	pg.form.side.SetSelectedSegment(values.StrSell)
	want("a sell with bids", "0.00000119")

	pg.form.price.Editor.SetText("0.5")
	want("typed", "0.5")
	f.setBook(nil, []libwallet.BookOrder{{Rate: 118, Qty: 200e8}})
	want("typed, a book update", "0.5")
	pg.form.reshown = true
	want("typed, shown again", "0.5")
	pg.form.kind.SetSelectedSegment(values.StrOrderMarket)
	pg.form.kind.SetSelectedSegment(values.StrLimit)
	want("typed, the kind changed", "0.5")

	pg.form.price.Editor.SetText("")
	want("emptied", "")
	want("emptied, a frame later", "")
	pg.form.reshown = true
	want("emptied, shown again", "0.00000118")

	pg.form.price.Editor.SetText("0.5")
	want("typed", "0.5")
	pg.pick("VAR/LTC") // its book is not there yet
	if pg.block != nil || pg.blockRead {
		t.Error("another market: the first one's block stands")
	}
	want("another market", "")
	waitFor(t, "the other market's best bid not set", func() bool { return price() == "0.00000029" })

	// A price typed before the book is there stays when it comes.
	f = formMarkets()
	f.openErr = errors.New("not yet")
	pg, _ = formPage(t, f)
	want("no book yet", "")
	pg.form.price.Editor.SetText("0.5")
	want("typed before the book", "0.5")
	f.openErr = nil
	pg.bookErr = nil
	pg.syncBook()
	want("typed, then the book", "0.5")

	// No orders on the other side and no trades: nothing.
	f = formMarkets()
	f.markets[0].Spot = nil
	pg, _ = formPage(t, f)
	f.setBook(nil, nil)
	want("nothing to go by", "")
}

// TestOrderFees: when the fees are asked for, what drops the ones shown, and
// that a click opens the dialog only at an estimate on the screen.
func TestOrderFees(t *testing.T) {
	f := formMarkets()
	pg, win := formPage(t, f)
	f.setBook([]libwallet.BookOrder{{Rate: 123, Qty: 200e8}, {Rate: 124, Qty: 400e8}}, []libwallet.BookOrder{{Rate: 120, Qty: 600e8}})
	click := func() int {
		pg.form.create().Click()
		formFrame(pg)
		return len(win.shown)
	}
	formSettle(t, pg)
	pg.mu.Lock()
	most := pg.form.most
	pg.mu.Unlock()
	if f.asks() != 0 || most == nil || most.Lots != 5 {
		t.Fatalf("no lots typed: %d fee questions, most lots %v", f.asks(), most)
	}
	if n := click(); n != 0 {
		t.Error("no lots typed: a dialog")
	}

	// A change drops the estimate shown, and an answer to the form before it.
	hold := make(chan struct{}, 9)
	f.hold = hold
	pg.form.lots.Editor.SetText("3")
	waitFor(t, "no question for 3 lots", func() bool { formFrame(pg); return f.asks() == 1 })
	pg.form.lots.Editor.SetText("2")
	formFrame(pg)
	formFrame(pg)
	if f.asks() != 1 {
		t.Error("a second question while the first is out")
	}
	hold <- struct{}{}
	waitFor(t, "no question for 2 lots", func() bool { formFrame(pg); return f.asks() == 2 })
	if swap, _ := pg.feesShown(); swap != 0 {
		t.Errorf("the fee of 3 lots shows for 2: %d", swap)
	}
	if n := click(); n != 0 {
		t.Error("no fee on the screen: a dialog")
	}
	hold <- struct{}{}
	formSettle(t, pg)
	if swap, _ := pg.feesShown(); swap != 200 || f.feesAsked[1].Qty != 400e8 {
		t.Errorf("fee %d for %+v", swap, f.feesAsked[1])
	}
	// More lots than the most: nothing to submit.
	pg.form.lots.Editor.SetText("6")
	formSettle(t, pg)
	if n := click(); n != 0 || pg.form.create().Enabled() {
		t.Error("6 lots of 5: a dialog, or the button on")
	}

	// A market order: a book update keeps the estimate until the answer.
	pg.form.kind.SetSelectedSegment(values.StrOrderMarket)
	pg.form.lots.Editor.SetText("3")
	hold <- struct{}{}
	waitFor(t, "no fee for the market order", func() bool { formFrame(pg); swap, _ := pg.feesShown(); return swap == 300 })
	f.setBook([]libwallet.BookOrder{{Rate: 125, Qty: 600e8}}, nil)
	waitFor(t, "no question after the book update", func() bool { formFrame(pg); return f.asks() == 4 })
	if swap, _ := pg.feesShown(); swap != 300 || f.feesAsked[3].Rate != 125 {
		t.Errorf("during the question after a book update: fee %d, asked at %d", swap, f.feesAsked[3].Rate)
	}
	hold <- struct{}{}
	formSettle(t, pg)
	if swap, _ := pg.feesShown(); swap != 400 {
		t.Errorf("after it: fee %d", swap)
	}
	// Fewer lots on offer than asked for.
	f.setBook([]libwallet.BookOrder{{Rate: 125, Qty: 400e8}}, nil)
	formFrame(pg)
	if n := click(); n != 0 || pg.form.create().Enabled() {
		t.Error("2 lots on offer of 3: a dialog, or the button on")
	}
	f.hold = nil
	f.setBook([]libwallet.BookOrder{{Rate: 125, Qty: 600e8}}, nil)
	formSettle(t, pg)

	// Over a minute old it is asked for again, over 2 it does not show.
	n := f.asks()
	age := func(d time.Duration) {
		pg.mu.Lock()
		pg.form.feesAt, pg.form.askedAt = time.Now().Add(-d), time.Now().Add(-d)
		pg.mu.Unlock()
	}
	f.hold = hold
	age(feeAge + time.Second)
	waitFor(t, "a minute old: not asked again", func() bool { formFrame(pg); return f.asks() == n+1 })
	if swap, _ := pg.feesShown(); swap == 0 {
		t.Error("a minute old: not shown")
	}
	age(2*feeAge + time.Second)
	if n := click(); n != 0 {
		t.Error("2 minutes old: a dialog")
	}
	// A question core never answers holds the place no longer than askLimit.
	age(askLimit + time.Second)
	waitFor(t, "a hung question holds back the next", func() bool { formFrame(pg); return f.asks() == n+2 })
	hold <- struct{}{}
	hold <- struct{}{}
	f.hold = nil
	formSettle(t, pg)

	// A failure shows in the fees' place and opens nothing.
	f.omu.Lock()
	f.feeErr = errors.New("no fee rate")
	f.omu.Unlock()
	pg.form.lots.Editor.SetText("2")
	formSettle(t, pg)
	if swap, failed := pg.feesShown(); swap != 0 || failed != "no fee rate" {
		t.Errorf("a failed estimate: fee %d, line %q", swap, failed)
	}
	f.omu.Lock()
	f.feeErr = nil // before the click, which asks again at once
	f.omu.Unlock()
	if n := click(); n != 0 {
		t.Error("a failed estimate: a dialog")
	}
	formSettle(t, pg)
	if swap, failed := pg.feesShown(); swap == 0 || failed != "" {
		t.Errorf("asked again: fee %d, line %q", swap, failed)
	}
	if n := click(); n != 1 {
		t.Errorf("a fee on the screen: %d dialogs, want 1", n)
	}
}

// drawnText is every text a widget draws, in the order of drawing.
func drawnText(l interface{ Layout(C) D }, width int) []string {
	var o op.Ops
	l.Layout(layout.Context{Ops: &o, Source: new(input.Router).Source(), Constraints: layout.Exact(image.Pt(width, 3000))})
	refs := reflect.ValueOf(&o).Elem().FieldByName("Internal").FieldByName("stringRefs")
	texts := make([]string, refs.Len())
	for i := range texts {
		texts[i] = refs.Index(i).String()
	}
	return texts
}

// inOrder is whether the texts stand in drawn in this order, others between.
func inOrder(drawn []string, texts ...string) bool {
	for _, d := range drawn {
		if len(texts) > 0 && d == texts[0] {
			texts = texts[1:]
		}
	}
	return len(texts) == 0
}

// TestOrderDrawn: what the form and the dialog have on the screen for each
// kind and side, in figures, and that the dialog's order is the one placed.
func TestOrderDrawn(t *testing.T) {
	const fees, high, redeem = "0.000001", "about 0.00001 %s at the highest network fee VARDEX allows", "0.00000007"
	moves := "If the price moves before the order is matched, it may fill at a worse price, but never past the price limit, or fill in part or not at all."
	for _, c := range []struct {
		side, kind string
		now        bool
		most       string
		figures    []string // on the form and in the dialog alike; a value is drawn before its label
		title      string
		price      []string
	}{
		{values.StrBuy, values.StrLimit, false, "Max Buy: 3 lots",
			[]string{"0.000738 BTC", "You give", "600 VAR", "You get", fees + " BTC", "Est. swap fee", fmt.Sprintf(high, "BTC"), redeem + " VAR", "Est. redeem fee"},
			"Limit buy · VAR/BTC", []string{"0.00000123 BTC", "Price"}},
		{values.StrSell, values.StrLimit, true, "Max Sell: 3 lots",
			[]string{"600 VAR", "You give", "0.000738 BTC", "You get", fees + " VAR", "Est. swap fee", fmt.Sprintf(high, "VAR"), redeem + " BTC", "Est. redeem fee"},
			"Limit sell (immediate) · VAR/BTC", []string{"0.00000123 BTC", "Price"}},
		{values.StrBuy, values.StrLimit, true, "Max Buy: 3 lots",
			[]string{"0.000738 BTC", "You give", "600 VAR", "You get"},
			"Limit buy (immediate) · VAR/BTC", []string{"0.00000123 BTC", "Price"}},
		{values.StrBuy, values.StrOrderMarket, false, "Max Buy: 3 lots",
			[]string{"≈ 0.000742 BTC", "You give (estimate)", "at most 0.000744 BTC", "≈ 600 VAR", "You get (estimate)", fees + " BTC", "Est. swap fee", fmt.Sprintf(high, "BTC")},
			"Market buy · VAR/BTC", []string{"0.00000124 BTC", "Price limit"}},
		{values.StrSell, values.StrOrderMarket, false, "Max Sell: 3 lots",
			[]string{"600 VAR", "You give", "≈ 0.00072 BTC", "You get (estimate)", "at least 0.000714 BTC if filled in full", fees + " VAR", "Est. swap fee", fmt.Sprintf(high, "VAR")},
			"Market sell · VAR/BTC", []string{"0.00000119 BTC", "Price limit"}},
	} {
		name := c.title
		f := formMarkets()
		f.most.Lots = 3 // as many as the order's
		pg, win := formPage(t, f)
		asks := []libwallet.BookOrder{{Rate: 123, Qty: 200e8}, {Rate: 124, Qty: 400e8}, {Rate: 900, Qty: 200e8}}
		bids := []libwallet.BookOrder{{Rate: 122, Qty: 200e8}, {Rate: 119, Qty: 400e8}, {Rate: 1, Qty: 200e8}}
		f.setBook(asks, bids)
		pg.form.side.SetSelectedSegment(c.side)
		pg.form.kind.SetSelectedSegment(c.kind)
		pg.form.immediate.Value = c.now
		formFrame(pg)
		if c.kind == values.StrLimit {
			pg.form.price.Editor.SetText("0.00000123")
		}
		pg.form.lots.Editor.SetText("3")
		formSettle(t, pg)
		if drawn := drawnText(pg, 900); !inOrder(drawn, append([]string{c.most}, c.figures...)...) {
			t.Errorf("%s, the form: no %q %q in %q", name, c.most, c.figures, drawn)
		}
		side := asks
		if c.side == values.StrSell {
			side = bids
		}
		f.omu.Lock()
		if !slices.Equal(f.mostSide, side) || f.mostForm.Sell != (c.side == values.StrSell) || f.mostForm.Immediate != c.now {
			t.Errorf("%s: the most lots asked for %+v against %v", name, f.mostForm, f.mostSide)
		}
		f.omu.Unlock()

		pg.form.create().Click()
		formFrame(pg)
		if len(win.shown) != 1 {
			t.Fatalf("%s: %d dialogs", name, len(win.shown))
		}
		m := win.shown[0].(*orderModal)
		want := append(append([]string{"Confirm order", c.title}, c.price...), c.figures...)
		drawn := drawnText(m, 900)
		if !inOrder(drawn, want...) {
			t.Errorf("%s, the dialog: no %q in %q", name, want, drawn)
		}
		if market := c.kind == values.StrOrderMarket; slices.Contains(drawn, moves) != market {
			t.Errorf("%s: the line on price moves: %v", name, !market)
		}
		if o := m.terms.quote.Order; o.Now != (c.now || c.kind == values.StrOrderMarket) || o.Sell != (c.side == values.StrSell) || o.Qty != 600e8 {
			t.Errorf("%s: places %+v", name, o)
		}
		m.err = "refused"
		if !slices.Contains(drawnText(m, 900), "refused") {
			t.Errorf("%s: the refusal is not drawn", name)
		}
	}
}

// TestOrderFormLines: the lines on the form that no figure shows: VARDEX's
// limit, too few lots on offer, no match, a failure.
func TestOrderFormLines(t *testing.T) {
	f := formMarkets()
	f.most = libwallet.MostLots{Lots: 3, ByVARDEX: true}
	pg, _ := formPage(t, f)
	book := func(r uint64) []libwallet.BookOrder { return []libwallet.BookOrder{{Rate: r, Qty: 400e8}} }
	f.setBook(book(123), book(119))
	pg.form.kind.SetSelectedSegment(values.StrOrderMarket)
	pg.form.lots.Editor.SetText("3")
	formSettle(t, pg)
	const vardex, asks, bids = "With your bond and open orders, VARDEX allows 3 more lots now.", "Only 2 lots are on offer.", "There are bids for only 2 lots."
	matched := values.String(values.StrNothingMatched)
	check := func(what string, want ...string) {
		t.Helper()
		drawn := drawnText(pg, 900)
		for _, line := range []string{vardex, asks, bids, matched, "no figure"} {
			if slices.Contains(drawn, line) != slices.Contains(want, line) {
				t.Errorf("%s: %q drawn: %v", what, line, !slices.Contains(want, line))
			}
		}
	}
	check("a market buy", vardex, asks)
	pg.form.side.SetSelectedSegment(values.StrSell)
	formSettle(t, pg)
	check("a market sell", vardex, bids)
	pg.form.ended = true
	check("nothing matched", vardex, bids, matched)

	f.omu.Lock()
	f.mostErr = errors.New("no figure")
	f.omu.Unlock()
	pg.form.lots.Editor.SetText("1")
	formSettle(t, pg)
	check("a failure", "no figure")
	if pg.form.most != nil {
		t.Errorf("a failure: most lots %+v", pg.form.most)
	}
}

// TestFormQuestions: when the form asks core, and what a field that does not
// read or a wallet that is not ready does to it.
func TestFormQuestions(t *testing.T) {
	f := formMarkets()
	pg, win := formPage(t, f)
	book := func(r uint64) []libwallet.BookOrder { return []libwallet.BookOrder{{Rate: r, Qty: 800e8}} }
	f.setBook(book(125), nil)
	formSettle(t, pg)
	asked := f.mostAsked()
	settled := func(what string, want int) {
		t.Helper()
		formFrame(pg)
		formSettle(t, pg)
		if n := f.mostAsked() - asked; n != want {
			t.Errorf("%s: asked %d times, want %d", what, n, want)
		}
		asked = f.mostAsked()
	}
	pg.form.price.Editor.SetText("0.00000120")
	settled("a price typed", 1)
	f.setBook(book(124), nil)
	settled("the best ask moved, still over it", 0)
	f.setBook(book(120), nil)
	settled("the best ask moved to it", 1) // counted twice from here on
	pg.form.price.Editor.SetText("")
	settled("a buy with no price", 0)
	pg.form.side.SetSelectedSegment(values.StrSell)
	pg.form.price.Editor.SetText("")
	settled("a sell with no price", 1)

	pg.form.side.SetSelectedSegment(values.StrBuy)
	formFrame(pg)
	pg.form.price.Editor.SetText("x")
	pg.form.lots.Editor.SetText("y")
	formFrame(pg)
	if !pg.form.price.HasError() || !pg.form.lots.HasError() {
		t.Error("fields that do not read: no error")
	}

	// A change drops the figures at once, and so does the page's return.
	pg.form.price.Editor.SetText("0.00000120")
	pg.form.lots.Editor.SetText("2")
	formSettle(t, pg)
	pg.form.failed = "old"
	hold := make(chan struct{})
	f.omu.Lock()
	f.hold = hold
	f.omu.Unlock()
	none := func(what string) {
		t.Helper()
		pg.mu.Lock()
		defer pg.mu.Unlock()
		if pg.form.fees != nil || pg.form.most != nil || pg.form.failed != "" {
			t.Errorf("%s: fees %v, most %v, line %q", what, pg.form.fees, pg.form.most, pg.form.failed)
		}
	}
	pg.form.lots.Editor.SetText("3")
	formFrame(pg)
	none("changed")
	close(hold)
	formSettle(t, pg)
	pg.mu.Lock()
	pg.form.reshown, pg.form.failed = true, "old"
	pg.mu.Unlock()
	f.omu.Lock()
	f.hold = make(chan struct{})
	f.omu.Unlock()
	formFrame(pg)
	none("shown again")
	close(f.hold)
	formSettle(t, pg)
	pg.form.failed = "old"
	question, seq := pg.form.question, pg.form.seq
	pg.orderAnswered()
	none("after an order")
	pg.ask(twoMarkets()[0], libwallet.OrderForm{Lots: 3, Price: 123}, nil, libwallet.NewOrder{}, true, question, seq, time.Now())
	none("the answer to a question put before the order")

	// A wallet that is not ready: its text in the form's place, no question.
	f.wait = libwallet.WalletWait{Coin: "BTC", State: libwallet.WalletSyncing, Percent: 40}
	refreshed(pg)
	asked = f.mostAsked()
	settled("a wallet syncing", 0)
	pg.form.create().Click()
	formFrame(pg)
	if drawn := drawnText(pg, 900); !slices.Contains(drawn, "BTC wallet is syncing") || slices.Contains(drawn, "Lots") || len(win.shown) != 0 {
		t.Errorf("a wallet syncing: %q, %d dialogs", drawn, len(win.shown))
	}
}

// TestOrderDialogCopy: the dialog shows and places the order it was opened
// for, after the page has built one that differs in every value: another
// market, side, kind, price, count, fees, split and USD rate.
func TestOrderDialogCopy(t *testing.T) {
	var f *fakeMarkets
	var pg *MarketsPage
	for _, c := range []struct {
		kind, side, other string
		want              libwallet.NewOrder
	}{
		{values.StrLimit, values.StrSell, values.StrBuy, libwallet.NewOrder{BaseID: 1, QuoteID: 20, Sell: true, Now: true, Qty: 600e8, Rate: 122, Split: true}},
		{values.StrOrderMarket, values.StrSell, values.StrBuy, libwallet.NewOrder{BaseID: 1, QuoteID: 20, Sell: true, Now: true, Qty: 600e8, Rate: 119, Split: true}},
		{values.StrOrderMarket, values.StrBuy, values.StrSell, libwallet.NewOrder{BaseID: 1, QuoteID: 20, Now: true, Qty: 600e8, Rate: 124, Split: true}},
	} {
		f = formMarkets()
		f.split, f.show = true, true
		var win *modalWindow
		pg, win = formPage(t, f)
		f.setBook([]libwallet.BookOrder{{Rate: 123, Qty: 200e8}, {Rate: 124, Qty: 400e8}}, []libwallet.BookOrder{{Rate: 122, Qty: 200e8}, {Rate: 119, Qty: 400e8}})
		pg.form.side.SetSelectedSegment(c.side)
		pg.form.kind.SetSelectedSegment(c.kind)
		pg.form.immediate.Value = true
		pg.form.lots.Editor.SetText("3")
		formSettle(t, pg)
		pg.form.create().Click()
		formFrame(pg)
		if len(win.shown) != 1 {
			t.Fatalf("%s %s: %d dialogs", c.kind, c.side, len(win.shown))
		}
		m := win.shown[0].(*orderModal)
		shown := drawnText(m, 900)
		if !slices.ContainsFunc(shown, func(s string) bool { return strings.Contains(s, "$") }) {
			t.Errorf("%s %s: no USD line in %q", c.kind, c.side, shown)
		}

		f.mu.Lock()
		f.markets[1].Base, f.markets[1].BaseID = "ABC", 2
		f.mu.Unlock()
		pg.pick("ABC/LTC")
		refreshed(pg)
		f.setBook([]libwallet.BookOrder{{Rate: 900, Qty: 2000e8}}, []libwallet.BookOrder{{Rate: 800, Qty: 2000e8}})
		f.omu.Lock()
		f.split = false
		f.omu.Unlock()
		pg.form.side.SetSelectedSegment(c.other)
		pg.form.kind.SetSelectedSegment(values.StrLimit)
		pg.form.immediate.Value = false
		pg.form.lots.Editor.SetText("1")
		formSettle(t, pg)
		if swap, _ := pg.feesShown(); swap == 0 {
			t.Fatalf("%s %s: the page has no other order's fees", c.kind, c.side)
		}
		if got := drawnText(m, 900); !slices.Equal(got, shown) {
			t.Errorf("%s %s: the dialog changed:\n%q\n%q", c.kind, c.side, shown, got)
		}
		m.OnAttachedToNavigator(win)
		m.startup.Editor.SetText("pass")
		m.Handle(layout.Context{Ops: new(op.Ops)})
		m.btnConfirm.Click()
		m.Handle(layout.Context{Ops: new(op.Ops)})
		waitFor(t, "the dialog stayed", func() bool { win.mu.Lock(); defer win.mu.Unlock(); return win.dismissed == 1 })
		if len(f.placed) != 1 || f.placed[0] != c.want {
			t.Errorf("%s %s: placed %+v, want %+v", c.kind, c.side, f.placed, c.want)
		}
	}

	// Core's note that nothing matched shows on the form its order came from:
	// not on one changed since, nor past another order's dialog.
	f.noMatch()
	if pg.form.ended {
		t.Error("nothing matched: the line shows on a changed form")
	}
	first := pg.nothingMatched()
	pg.form.ended = true // an older order's
	last := pg.nothingMatched()
	if pg.form.ended {
		t.Error("nothing matched: an older order's line under a new one")
	}
	first()
	if pg.form.ended {
		t.Error("nothing matched: the line of an order before the last")
	}
	last()
	if !pg.form.ended {
		t.Error("nothing matched: no line")
	}
	pg.form.lots.Editor.SetText("2")
	formFrame(pg)
	if pg.form.ended {
		t.Error("the form changed: the line stays")
	}
	ended := pg.nothingMatched()
	pg.OnNavigatedFrom()
	ended()
	if pg.form.ended {
		t.Error("the page left: the line is kept for its return")
	}
}

// TestLowestPrice: below the market's lowest price the form says so, asks core
// for nothing and opens no dialog; at it, or with none known, the order goes.
func TestLowestPrice(t *testing.T) {
	defer values.SetUserLanguage(values.DefaultLanguage)
	const step = 10
	for _, c := range []struct {
		name, lang, side, kind string
		min, price             uint64 // of a market order, the book's
		immediate              bool
		line                   string // empty: the order goes
	}{
		{"buy, a step below", values.DefaultLanguage, values.StrBuy, values.StrLimit, 120, 110, false, "The lowest price on this market is 0.00000120 BTC."},
		{"an atom below", values.DefaultLanguage, values.StrBuy, values.StrLimit, 120, 119, false, "The lowest price on this market is 0.00000120 BTC."},
		{"sell, immediate", localizable.UKRAINIAN, values.StrSell, values.StrLimit, 120, 110, true, "Найнижча ціна на цьому ринку: 0,00000120 BTC."},
		{"sell, rounded up to it", values.DefaultLanguage, values.StrSell, values.StrLimit, 120, 111, false, ""},
		{"at it", values.DefaultLanguage, values.StrBuy, values.StrLimit, 120, 120, false, ""},
		{"none known", values.DefaultLanguage, values.StrBuy, values.StrLimit, 0, step, false, ""},
		{"market, an old order below it", values.DefaultLanguage, values.StrBuy, values.StrOrderMarket, 120, 110, false, "The lowest price on this market is 0.00000120 BTC."},
		{"market, at it", values.DefaultLanguage, values.StrSell, values.StrOrderMarket, 120, 120, false, ""},
	} {
		values.SetUserLanguage(c.lang)
		f := formMarkets()
		for i := range f.markets {
			f.markets[i].RateStep, f.markets[i].MinPrice = step, c.min
		}
		pg, win := formPage(t, f)
		book := []libwallet.BookOrder{{Rate: c.price, Qty: 600e8}}
		f.setBook(book, book)
		pg.form.side.SetSelectedSegment(c.side)
		pg.form.kind.SetSelectedSegment(c.kind)
		formFrame(pg)
		formSettle(t, pg)
		asked := f.mostAsked()
		pg.form.immediate.Value = c.immediate
		pg.form.price.Editor.SetText(rateText(c.price))
		pg.form.lots.Editor.SetText("2")
		formSettle(t, pg)
		pg.form.create().Click()
		formFrame(pg)
		if c.line == "" {
			if shown := c.kind == values.StrLimit && pg.form.price.HasError(); shown || len(win.shown) != 1 {
				t.Errorf("%s: %d dialogs, field error %v", c.name, len(win.shown), shown)
			}
			continue
		}
		pg.mu.Lock()
		m := *pg.current()
		pg.mu.Unlock()
		if got := lowestPrice(&m); got != c.line || !pg.form.price.HasError() {
			t.Errorf("%s: %q, want %q; shown %v", c.name, got, c.line, pg.form.price.HasError())
		}
		if n := f.mostAsked() - asked; n != 0 || f.asks() != 0 || len(win.shown) != 0 || pg.form.create().Enabled() {
			t.Errorf("%s: asked for the lots %d times, the fees %d; %d dialogs, Create on %v", c.name, n, f.asks(), len(win.shown), pg.form.create().Enabled())
		}
		// Raised to it, the line goes and the figures are asked for.
		if c.kind == values.StrLimit {
			pg.form.price.Editor.SetText(rateText(c.min))
			formSettle(t, pg)
			if pg.form.price.HasError() || f.asks() != 1 || !pg.form.create().Enabled() {
				t.Errorf("%s, then at it: field error %v, fees asked %d times", c.name, pg.form.price.HasError(), f.asks())
			}
		}
	}
}

// TestFiguresAfterOrder: once core returns from an order, placed or refused,
// Create Order opens nothing until the most lots and the fees are read again,
// and an answer to a question asked before the order does not count.
func TestFiguresAfterOrder(t *testing.T) {
	for _, refusal := range []error{nil, errors.New("order exceeds the limit")} {
		f := formMarkets()
		pg, win := formPage(t, f)
		create := func() int {
			pg.form.create().Click()
			formFrame(pg)
			return len(win.shown)
		}
		pg.form.lots.Editor.SetText("3")
		formSettle(t, pg)
		if create() != 1 {
			t.Fatal("no dialog")
		}
		// A question put before the order, still out when it is placed.
		before, after := make(chan struct{}), make(chan struct{})
		f.omu.Lock()
		f.hold = before
		f.omu.Unlock()
		n := f.asks()
		pg.mu.Lock()
		pg.form.askedAt = time.Now().Add(-feeAge - time.Second)
		pg.mu.Unlock()
		waitFor(t, "no question before the order", func() bool { formFrame(pg); return f.asks() == n+1 })

		f.omu.Lock()
		f.hold, f.placing = after, func() error { return refusal }
		f.omu.Unlock()
		m := win.shown[0].(*orderModal)
		m.OnAttachedToNavigator(win)
		m.startup.Editor.SetText("pass")
		m.Handle(layout.Context{Ops: new(op.Ops)})
		m.btnConfirm.Click()
		m.Handle(layout.Context{Ops: new(op.Ops)})
		waitFor(t, "no answer to the order", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return !m.busy })

		if create() != 1 {
			t.Errorf("refusal %v: a dialog on the figures of before the order", refusal)
		}
		waitFor(t, "no question after the order", func() bool { formFrame(pg); return f.asks() == n+2 })
		close(before)
		time.Sleep(20 * time.Millisecond) // for the old answer, which nothing marks
		if swap, _ := pg.feesShown(); swap != 0 || create() != 1 {
			t.Errorf("refusal %v: the answer from before the order counts: fee %d", refusal, swap)
		}
		f.omu.Lock()
		f.most.Lots = 2 // the order took the rest
		f.omu.Unlock()
		pg.orderAnswered()
		close(after)
		formSettle(t, pg)
		if create() != 1 || pg.form.create().Enabled() {
			t.Errorf("refusal %v: 3 lots of the 2 left: a dialog, or the button on", refusal)
		}
		// The form is still the order's, so its end still shows.
		f.noMatch()
		if !pg.form.ended {
			t.Errorf("refusal %v: nothing matched: no line", refusal)
		}
	}
}

// TestOrderDialog: Confirm needs a password and sends once; the dialog is
// locked until the answer, or until an answer is long overdue; a refusal shows
// in it, in core's words.
func TestOrderDialog(t *testing.T) {
	f := formMarkets()
	pg, _ := formPage(t, f)
	terms := orderTerms{base: "VAR", quoteCoin: "BTC", form: libwallet.OrderForm{Lots: 1, Price: 123}, quote: libwallet.OrderQuote{Order: libwallet.NewOrder{Qty: 200e8, Rate: 123}}}
	answer := make(chan error)
	f.placing = func() error { return <-answer }
	open := func() (*orderModal, *modalWindow) {
		win := new(modalWindow)
		m := newOrderModal(pg.Load, f, terms, nil, func() {})
		m.OnAttachedToNavigator(win)
		return m, win
	}
	handle := func(m *orderModal) { m.Handle(layout.Context{Ops: new(op.Ops)}) }
	confirm := func(m *orderModal, pass string) {
		m.startup.Editor.SetText(pass)
		handle(m)
		m.btnConfirm.Click()
		handle(m)
	}
	cancel := func(m *orderModal) { m.btnCancel.Click(); handle(m) }
	state := func(m *orderModal) (busy bool, line string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.busy, m.err
	}
	closed := func(win *modalWindow) int { win.mu.Lock(); defer win.mu.Unlock(); return win.dismissed }
	placed := func() int { f.omu.Lock(); defer f.omu.Unlock(); return len(f.placed) }

	m, win := open()
	confirm(m, "")
	if busy, _ := state(m); busy || m.btnConfirm.Enabled() {
		t.Error("no password: Confirm is on")
	}
	confirm(m, "pass")
	// Cleared on the frame, as the dialog's end is not on it.
	if m.startup.Editor.Text() != "" {
		t.Error("the password stays while the order is out")
	}
	waitFor(t, "not placed", func() bool { return placed() == 1 })
	confirm(m, "pass")
	cancel(m)
	if placed() != 1 || closed(win) != 0 {
		t.Errorf("while core has it: placed %d times, closed %d", placed(), closed(win))
	}
	answer <- errors.New("new order request failed: timed out")
	waitFor(t, "no refusal in the dialog", func() bool {
		busy, line := state(m)
		return !busy && strings.HasPrefix(line, "new order request failed")
	})
	handle(m)
	cancel(m)
	if closed(win) != 1 || m.startup.Editor.Text() != "" {
		t.Errorf("after the answer: closed %d times, password %q", closed(win), m.startup.Editor.Text())
	}

	// A wrong password is the field's error, and nothing is placed.
	f.verifyErr = errors.New(utils.ErrInvalidPassphrase)
	m, _ = open()
	confirm(m, "wrong")
	waitFor(t, "the wrong password hangs", func() bool { busy, _ := state(m); return !busy })
	handle(m)
	if placed() != 1 || !m.startup.HasError() {
		t.Errorf("a wrong password: placed %d, field error %v", placed(), m.startup.HasError())
	}
	f.verifyErr = nil

	// No answer in time: it can be closed, and never says nothing was placed.
	m, win = open()
	m.wait = time.Millisecond
	confirm(m, "pass")
	waitFor(t, "still locked", func() bool { _, line := state(m); return line == values.String(values.StrOrderNoAnswer) })
	confirm(m, "pass")
	if placed() != 2 || m.btnConfirm.Enabled() || m.btnCancel.Text != "Close" {
		t.Errorf("no answer: placed %d times, Confirm on %v, the other button %q", placed(), m.btnConfirm.Enabled(), m.btnCancel.Text)
	}
	cancel(m)
	if closed(win) != 1 {
		t.Error("no answer in time: it cannot be closed")
	}
	answer <- nil
	waitFor(t, "no end", func() bool { busy, _ := state(m); return !busy })
	if closed(win) != 1 {
		t.Error("closed twice")
	}

	// A refusal after the dialog was closed shows as a toast.
	m, _ = open()
	m.wait = time.Millisecond
	confirm(m, "pass")
	waitFor(t, "still locked", func() bool { _, line := state(m); return line == values.String(values.StrOrderNoAnswer) })
	cancel(m)
	answer <- errors.New("refused late")
	waitFor(t, "a refusal after the close is lost", func() bool { msg, ok := pg.Toast.Message(); return msg == "refused late" && !ok })

	// Another order while core has not returned from the last.
	f.placing = func() error { return libwallet.ErrTradingOrderOut }
	m, win = open()
	confirm(m, "pass")
	if m.btnCancel.Text != "Cancel" {
		t.Errorf("before the refusal: the other button %q", m.btnCancel.Text)
	}
	waitFor(t, "a second order: another line", func() bool { _, line := state(m); return line == values.String(values.StrOrderNoAnswer) })
	n := placed()
	confirm(m, "pass")
	if placed() != n || m.btnConfirm.Enabled() || m.btnCancel.Text != "Close" {
		t.Errorf("a second order refused: placed %d more, Confirm on %v, the other button %q", placed()-n, m.btnConfirm.Enabled(), m.btnCancel.Text)
	}
	cancel(m)
	if closed(win) != 1 {
		t.Error("a second order refused: it cannot be closed")
	}

	// An answer that comes late, a refusal, unlocks the dialog.
	f.placing = func() error { return <-answer }
	m, _ = open()
	m.wait = time.Millisecond
	confirm(m, "pass")
	waitFor(t, "still locked", func() bool { _, line := state(m); return line == values.String(values.StrOrderNoAnswer) })
	answer <- errors.New("refused")
	waitFor(t, "the late refusal does not show", func() bool { _, line := state(m); return line == "refused" })
	m.startup.Editor.SetText("pass")
	handle(m)
	if !m.btnConfirm.Enabled() || m.btnCancel.Text != "Cancel" {
		t.Errorf("after the late refusal: Confirm on %v, the other button %q", m.btnConfirm.Enabled(), m.btnCancel.Text)
	}
}

// TestOrderLines: the figures of each kind and side, as the form and the
// dialog show them, in both languages.
func TestOrderLines(t *testing.T) {
	m := formMarkets().markets[0]
	asks := []libwallet.BookOrder{{Rate: 123, Qty: 200e8}, {Rate: 124, Qty: 400e8}}
	bids := []libwallet.BookOrder{{Rate: 2000, Qty: 400e8}, {Rate: 240, Qty: 600e8}}
	lines := func(o libwallet.OrderForm) (got []orderLine) {
		side := asks
		if o.Sell {
			side = bids
		}
		q, ok := m.OrderQuote(o, side)
		if !ok {
			t.Fatalf("%+v: no order", o)
		}
		terms := orderTerms{base: "VAR", quoteCoin: "BTC", form: o, quote: q, usd: "≈ $1", fees: libwallet.OrderFees{Swap: 500, SwapHigh: 7650, Redeem: 1000}}
		return terms.lines()
	}
	for _, c := range []struct {
		name string
		o    libwallet.OrderForm
		want []orderLine
	}{
		{"limit buy", libwallet.OrderForm{Lots: 3, Price: 123}, []orderLine{
			{"Price", "0.00000123 BTC", "", ""},
			{"You give", "0.000738 BTC", "≈ $1", ""}, {"You get", "600 VAR", "", ""},
			{"Est. swap fee", "0.000005 BTC", "", "about 0.0000765 BTC at the highest network fee VARDEX allows"}, {"Est. redeem fee", "0.00001 VAR", "", ""}}},
		{"limit sell", libwallet.OrderForm{Sell: true, Lots: 3, Price: 240}, []orderLine{
			{"Price", "0.00000240 BTC", "", ""},
			{"You give", "600 VAR", "≈ $1", ""}, {"You get", "0.00144 BTC", "", ""},
			{"Est. swap fee", "0.000005 VAR", "", "about 0.0000765 VAR at the highest network fee VARDEX allows"}, {"Est. redeem fee", "0.00001 BTC", "", ""}}},
		{"market buy", libwallet.OrderForm{Market: true, Lots: 3}, []orderLine{
			{"Price limit", "0.00000124 BTC", "", ""},
			{"You give (estimate)", "≈ 0.000742 BTC", "≈ $1", "at most 0.000744 BTC"}, {"You get (estimate)", "≈ 600 VAR", "", ""},
			{"Est. swap fee", "0.000005 BTC", "", "about 0.0000765 BTC at the highest network fee VARDEX allows"}, {"Est. redeem fee", "0.00001 VAR", "", ""}}},
		{"market sell", libwallet.OrderForm{Sell: true, Market: true, Lots: 3}, []orderLine{
			{"Price limit", "0.00000240 BTC", "", ""},
			{"You give", "600 VAR", "≈ $1", ""}, {"You get (estimate)", "≈ 0.00848 BTC", "", "at least 0.00144 BTC if filled in full"},
			{"Est. swap fee", "0.000005 VAR", "", "about 0.0000765 VAR at the highest network fee VARDEX allows"}, {"Est. redeem fee", "0.00001 BTC", "", ""}}},
	} {
		if got := lines(c.o); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n%q, want\n%q", c.name, got, c.want)
		}
	}
	same := orderTerms{base: "VAR", quoteCoin: "BTC", fees: libwallet.OrderFees{Swap: 500, SwapHigh: 500, Redeem: 1000}}
	if got := same.feeLines(); got[0].under != "" {
		t.Errorf("no higher than the estimate: %q", got[0].under)
	}
	values.SetUserLanguage(localizable.UKRAINIAN)
	defer values.SetUserLanguage(values.DefaultLanguage)
	if got := lines(libwallet.OrderForm{Sell: true, Market: true, Lots: 3}); got[0].label != "Гранична ціна" || got[1].label != "Ви віддаєте" || !strings.HasPrefix(got[2].under, "щонайменше ") || got[3].under != "близько 0,0000765 VAR за найвищої комісії мережі, яку дозволяє VARDEX" {
		t.Errorf("in Ukrainian: %q", got)
	}

	// The USD line: the coin a buy gives, or what the VAR a sell gives is worth.
	pg, _ := formPage(t, formMarkets())
	pg.usdRate, pg.usdShow = 100_000, true
	for _, c := range []struct {
		o    libwallet.OrderForm
		want string
	}{
		{libwallet.OrderForm{Lots: 3, Price: 123}, "≈ $73.80"},
		{libwallet.OrderForm{Market: true, Lots: 3}, "≈ $74.20"},
		{libwallet.OrderForm{Sell: true, Lots: 3, Price: 240}, "≈ $144.00"},
		{libwallet.OrderForm{Sell: true, Market: true, Lots: 3}, "≈ $848.00"},
	} {
		side := asks
		if c.o.Sell {
			side = bids
		}
		q, _ := m.OrderQuote(c.o, side)
		if got := strings.Replace(pg.giveUSD(c.o, q), ",", ".", 1); got != c.want {
			t.Errorf("%+v: %q, want %q", c.o, got, c.want)
		}
	}
}

// TestFormBlock: what stands in place of the form, the first that applies.
func TestFormBlock(t *testing.T) {
	live, pending := make([]libwallet.TradingBond, 1), []libwallet.PendingBond{{Symbol: "BTC", Confs: 1, Required: 6}}
	noServer := libwallet.ErrTradingNoServer
	for _, c := range []struct {
		name  string
		st    libwallet.BondStatus
		err   error
		ready libwallet.WalletReadiness
		title string // empty: the form
		line  string
		bond  bool
	}{
		{"can trade", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, 0, "", "", false},
		{"disabled, no server", libwallet.BondStatus{Account: true, Disabled: true}, noServer, 0, "VARDEX account disabled", "", true},
		{"no server, no bond", libwallet.BondStatus{}, noServer, 0, "Cannot reach the server", "Orders can be placed once Skarb reconnects.", false},
		{"no bond, syncing", libwallet.BondStatus{}, nil, libwallet.WalletSyncing, "Post a bond to trade", "", true},
		{"an expired bond only", libwallet.BondStatus{Account: true, Expired: live}, nil, 0, "Post a bond to trade", "", true},
		{"bond pending", libwallet.BondStatus{Account: true, Pending: pending}, nil, libwallet.WalletSyncing, "Bond waiting for confirmations", "1 of 6", false},
		{"pending, but in tier", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live, Pending: pending}, nil, 0, "", "", false},
		{"penalties and a pending bond", libwallet.BondStatus{Account: true, Penalties: 1, Live: live, Pending: pending}, nil, 0, "Bond waiting for confirmations", "1 of 6", false},
		{"penalties", libwallet.BondStatus{Account: true, Penalties: 1, Live: live}, nil, libwallet.WalletSyncing, "VARDEX account suspended", "An extra bond for each penalty lets you trade again.", true},
		{"a login not accepted", libwallet.BondStatus{Account: true, Live: live}, nil, 0, "", "", false}, // 0 lots allowed
		{"syncing", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, libwallet.WalletSyncing, "LTC wallet is syncing", "42%", false},
		{"sync off", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, libwallet.WalletSyncOff, "Swaps do not progress while sync is off.", "", false},
		{"not loaded", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, libwallet.WalletNotLoaded, "The LTC wallet for trading did not open. Restart Skarb.", "", false},
		{"not opened, to repair", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, libwallet.WalletNotOpened, "The LTC wallet for trading did not open. Repair it on the LTC page.", "", false},
		{"under repair", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, libwallet.WalletRepairing, "The LTC wallet is being repaired. Keep Skarb open.", "", false},
		{"repaired, a swap not sent", libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live}, nil, libwallet.WalletSwapUnsent, "The LTC wallet has synced, but a swap of yours is not sent yet. If it is not sent in a few minutes, restart Skarb to send it.", "", false},
	} {
		c.st.ServerKnown = c.err == nil
		var got formBlock
		if b := blockOf(&c.st, c.err, libwallet.WalletWait{Coin: "LTC", State: c.ready, Percent: 42}); b != nil {
			got = *b
		}
		want := formBlock{title: c.title, line: c.line, bond: c.bond}
		if c.line == "42%" {
			want.bar, want.percent = true, 42
		}
		if got != want {
			t.Errorf("%s: %+v, want %+v", c.name, got, want)
		}
	}

	if b := blockOf(&libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live, ServerKnown: true}, nil, libwallet.WalletWait{Coin: "BTC", State: libwallet.WalletSyncing, Percent: -1}); b == nil || b.line != "" || b.bar {
		t.Errorf("no peers: %+v", b)
	}

	if b := blockOf(&libwallet.BondStatus{Account: true, EffectiveTier: 1, Live: live, ServerKnown: true}, nil, libwallet.WalletWait{Coin: "VAR", State: libwallet.WalletNotOpened}); b == nil || b.title != "The VAR wallet for trading did not open. Restart Skarb." {
		t.Errorf("VAR, which no repair makes again: %+v", b)
	}

	// Nothing is asked and nothing submitted under one; its button opens Bond.
	f := formMarkets()
	f.status = &libwallet.BondStatus{ServerKnown: true}
	pg, win := formPage(t, f)
	bonds := 0
	pg.toBond = func() { bonds++ }
	pg.form.lots.Editor.SetText("1")
	formFrame(pg)
	pg.form.create().Click()
	formFrame(pg)
	pg.form.bond.Click()
	formFrame(pg)
	if f.asks() != 0 || len(win.shown) != 0 || bonds != 1 {
		t.Errorf("no bond: %d questions, %d dialogs, Bond opened %d times", f.asks(), len(win.shown), bonds)
	}
	f.omu.Lock()
	f.status = nil
	f.omu.Unlock()
	refreshed(pg)
	formSettle(t, pg)
	if f.asks() != 1 {
		t.Errorf("the bond is live: %d fee questions", f.asks())
	}
}

// TestOrderFormDraws draws the form and the dialog in each state they have.
func TestOrderFormDraws(t *testing.T) {
	size := image.Pt(900, 1000)
	f := formMarkets()
	f.most.ByVARDEX = true
	pg, win := formPage(t, f)
	defer pg.stop()
	f.setBook([]libwallet.BookOrder{{Rate: 125, Qty: 600e8}}, nil)
	draw := func(l interface{ Layout(C) D }) {
		l.Layout(layout.Context{Ops: new(op.Ops), Source: new(input.Router).Source(), Constraints: layout.Exact(size)})
	}
	for _, kind := range []string{values.StrLimit, values.StrOrderMarket} {
		for _, side := range []string{values.StrBuy, values.StrSell} {
			for _, lots := range []string{"", "3", "x"} {
				pg.form.kind.SetSelectedSegment(kind)
				pg.form.side.SetSelectedSegment(side)
				pg.form.lots.Editor.SetText(lots)
				formSettle(t, pg)
				pg.form.ended = true
				draw(pg)
			}
		}
	}
	pg.form.side.SetSelectedSegment(values.StrBuy)
	pg.form.lots.Editor.SetText("3")
	formSettle(t, pg)
	pg.form.create().Click()
	formFrame(pg)
	if len(win.shown) != 1 {
		t.Fatalf("%d dialogs", len(win.shown))
	}
	m := win.shown[0].(*orderModal)
	draw(m)
	m.busy, m.err = true, "no"
	draw(m)
	pg.mu.Lock()
	pg.block = &formBlock{"title", "line", true, true, 40}
	pg.mu.Unlock()
	draw(pg)
}
