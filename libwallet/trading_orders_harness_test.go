//go:build harness && !android && !ios

package libwallet

import (
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
)

// varBTCMarket is the server's VAR/BTC market, as the Markets page reads it.
func (h *tradingHarness) varBTCMarket(t *testing.T) *TradingMarket {
	t.Helper()
	markets, _, err := h.mgr.TradingMarkets()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(markets, func(m TradingMarket) bool { return m.BaseID == mon.BipID && m.QuoteID == btc.BipID })
	if i < 0 {
		t.Fatalf("no VAR/BTC in %v", markets)
	}
	return &markets[i]
}

// pastEpoch waits for the order to leave its epoch and returns it.
func (h *tradingHarness) pastEpoch(t *testing.T, id string) *TradingOrder {
	t.Helper()
	var o *TradingOrder
	waitFor(t, "the end of the order's epoch", time.Minute, func() bool {
		var err error
		if o, err = h.order(id); err != nil {
			t.Fatal(err)
		}
		return o.Status != OrderPending
	})
	return o
}

// cancel cancels a booked order the way My orders does.
func (h *tradingHarness) cancel(t *testing.T, id string) {
	t.Helper()
	if err := h.mgr.TradingCancelOrder(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the cancel", 2*time.Minute, func() bool {
		o, err := h.order(id)
		return err == nil && o.Status == OrderCanceled
	})
}

// TestOrderOneCoin: a BTC buy of the most lots offered, by a wallet whose one
// coin also holds the bond reserve. Only a split can fund it: core's estimate
// without one is empty. The form shows its swap fee, and the order goes out.
func TestOrderOneCoin(t *testing.T) {
	h := newTradingHarness(t)
	host := vardexHosts[h.mgr.NetType()]
	addr, err := h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	btcCtl(t, "alpha", "sendtoaddress", addr, "0.024")
	btcCtl(t, "mine-alpha", "1")
	h.coreBTC(t, "the coin", func(have uint64) bool { return have >= 2_400_000 })
	xc, err := h.core.Exchange(host)
	if err != nil {
		t.Fatal(err)
	}
	assetID, maintain := uint32(btc.BipID), true
	if _, err := h.core.PostBond(&core.PostBondForm{Addr: host, AppPass: []byte(hStartup), Asset: &assetID, Bond: xc.BondAssets["btc"].Amt, MaintainTier: &maintain}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the server to hold the bond", 3*time.Minute, func() bool {
		if x, err := h.core.Exchange(host); err == nil && x.Auth.LiveStrength >= 1 {
			return true
		}
		btcCtl(t, "mine-alpha", "1")
		time.Sleep(2 * time.Second)
		return false
	})
	waitFor(t, "a bond reserve on the one coin", time.Minute, func() bool {
		bal, err := h.core.AssetBalance(btc.BipID)
		return err == nil && bal.BondReserves > 0 && bal.Available > 0 && bal.Immature == 0
	})

	m := h.varBTCMarket(t)
	if none, err := h.mgr.TradingMostLots(m, OrderForm{Sell: true, Price: 500_000}, nil); err != nil || none != (MostLots{}) {
		t.Errorf("a sell with no VAR: most lots %+v, %v, want 0 by the wallet", none, err)
	}
	if m.MinPrice == 0 || m.MinPrice%m.RateStep != 0 {
		t.Errorf("lowest price %d with a rate step of %d", m.MinPrice, m.RateStep)
	}
	f := OrderForm{Price: 500_000}
	most, err := h.mgr.TradingMostLots(m, f, nil)
	if err != nil {
		t.Fatal(err)
	}
	if most.Lots == 0 || most.ByVARDEX {
		t.Fatalf("most lots %+v, want what the wallet funds", most)
	}
	f.Lots = most.Lots
	q, ok := m.OrderQuote(f, nil)
	if !ok {
		t.Fatalf("no order for %+v", f)
	}
	fees, err := h.mgr.TradingOrderFees(q.Order)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d lots, fees %+v", most.Lots, fees)
	if !fees.Order.Split {
		t.Error("funded without a split: not the case this test is for")
	}
	if fees.Swap == 0 || fees.Redeem == 0 {
		t.Errorf("fees %+v", fees)
	}
	id, err := h.mgr.TradingPlaceOrder(fees.Order, hStartup, nil)
	if err != nil {
		t.Fatalf("placing the most lots: %v", err)
	}
	if o := h.pastEpoch(t, id); o.Status != OrderBooked {
		t.Errorf("status %v, want booked", o.Status)
	}
	if open, err := h.mgr.TradingOpenOrders(); err != nil || len(open) != 1 || open[0].ID != id {
		t.Errorf("Orders lists %+v, %v, want the booked order", open, err)
	}
	h.cancel(t, id)
}

// orderRig places orders as the form and its dialog do, against the
// counterparty's.
type orderRig struct {
	*swapRig
	m    *TradingMarket
	book TradingBook
}

// stand books a one-lot order of the counterparty at each rate.
func (r *orderRig) stand(sell bool, rates ...uint64) (ids []dex.Bytes) {
	r.t.Helper()
	for _, rate := range rates {
		o, err := r.cp.Trade([]byte("counterparty pass"), &core.TradeForm{
			Host: vardexHosts[r.h.mgr.NetType()], IsLimit: true, Sell: sell, Base: mon.BipID, Quote: btc.BipID, Qty: r.m.LotSize, Rate: rate,
		})
		if err != nil {
			r.t.Fatal(err)
		}
		ids = append(ids, o.ID)
	}
	return ids
}

// booked waits for the book's side, the asks or the bids, to have one lot at
// each rate, best first, and nothing else.
func (r *orderRig) booked(sell bool, rates ...uint64) []BookOrder {
	r.t.Helper()
	var side []BookOrder
	want := make([]BookOrder, len(rates))
	for i, rate := range rates {
		want[i] = BookOrder{Rate: rate, Qty: r.m.LotSize}
	}
	waitFor(r.t, "the book", time.Minute, func() bool {
		var err error
		if side, err = r.book.Side(!sell); err != nil { // Side is by the user's side
			r.t.Fatal(err)
		}
		return slices.Equal(side, want)
	})
	return side
}

// quote is the order the dialog would hold for the form at the book's side.
func (r *orderRig) quote(f OrderForm, side []BookOrder) NewOrder {
	r.t.Helper()
	most, err := r.h.mgr.TradingMostLots(r.m, f, side)
	if err != nil || most.Lots < f.Lots {
		r.t.Fatalf("%+v: most lots %+v, %v", f, most, err)
	}
	q, ok := r.m.OrderQuote(f, side)
	if !ok {
		r.t.Fatalf("%+v: no order, %+v", f, q)
	}
	fees, err := r.h.mgr.TradingOrderFees(q.Order)
	if err != nil || fees.Swap == 0 || fees.Redeem == 0 {
		r.t.Fatalf("%+v: fees %+v, %v", f, fees, err)
	}
	return fees.Order
}

// place places the order and returns it past its epoch, and whether core said
// nothing matched.
func (r *orderRig) place(o NewOrder) (*TradingOrder, bool) {
	r.t.Helper()
	unmatched := make(chan struct{}, 1)
	id, err := r.h.mgr.TradingPlaceOrder(o, hStartup, func() { unmatched <- struct{}{} })
	if err != nil {
		r.t.Fatalf("%+v: %v", o, err)
	}
	ord := r.h.pastEpoch(r.t, id)
	select {
	case <-unmatched:
		return ord, true
	case <-time.After(3 * time.Second):
		return ord, false
	}
}

// filled checks that the order filled in part or whole at the rates, a lot
// each, and is not booked.
func (r *orderRig) filled(what string, o *TradingOrder, percent string, rates ...uint64) {
	r.t.Helper()
	var got []uint64
	for _, m := range o.Matches {
		if m.Qty != r.m.LotSize {
			r.t.Errorf("%s: a match of %d", what, m.Qty)
		}
		got = append(got, m.Rate)
	}
	slices.Sort(got)
	slices.Sort(rates)
	if o.Filled != percent || !slices.Equal(got, rates) || o.Status != OrderExecuted {
		r.t.Errorf("%s: filled %s%% at %v, status %v; want %s%% at %v, executed", what, o.Filled, got, o.Status, percent, rates)
	}
}

// settled waits until every swap is done, which frees the server's limit.
func (r *orderRig) settled(what string) {
	r.t.Helper()
	r.mined(what+" settled", 6*time.Minute, func() bool {
		open, err := r.h.mgr.TradingOpenOrders()
		if err != nil {
			r.t.Fatal(err)
		}
		cp, _, err := r.cp.ActiveOrders()
		if err != nil {
			r.t.Fatal(err)
		}
		n := 0
		for _, o := range cp[vardexHosts[r.h.mgr.NetType()]] {
			for _, m := range o.Matches {
				if m.Active && !m.IsCancel {
					n++
				}
			}
		}
		return len(open) == 0 && n == 0
	})
}

// TestOrderKinds: each kind and side of 2 lots fills at the counterparty's
// rates. With the book moved after the dialog opened, a market order takes
// only what is left within its price limit, and none of its rest is booked;
// one that takes nothing says so and gets its coins back. An order goes out
// after a send left the trading account locked.
func TestOrderKinds(t *testing.T) {
	h := newTradingHarness(t)
	rig := swapRigOn(t, h)
	h.fund(t, 5, 0)
	h.fund(t, 5, 0)
	addr, err := h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	btcCtl(t, "alpha", "sendtoaddress", addr, "0.1")
	btcCtl(t, "mine-alpha", "1")
	h.coreBTC(t, "0.2 BTC", func(have uint64) bool { return have >= 20_000_000 })
	h.settle(t)
	m := h.varBTCMarket(t)
	book, err := h.mgr.OpenTradingBook(m.BaseID, m.QuoteID, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer book.Close()
	r := &orderRig{swapRig: rig, m: m, book: book}
	r.booked(true)
	r.booked(false)

	r.stand(true, 1_000_000, 1_010_000)
	asks := r.booked(true, 1_000_000, 1_010_000)
	o, _ := r.place(r.quote(OrderForm{Lots: 2, Price: 1_010_000}, asks))
	r.filled("limit buy", o, "100.0", 1_000_000, 1_010_000)
	r.stand(false, 990_000, 980_000)
	bids := r.booked(false, 990_000, 980_000)
	o, _ = r.place(r.quote(OrderForm{Sell: true, Lots: 2, Price: 980_000}, bids))
	r.filled("limit sell", o, "100.0", 990_000, 980_000)
	r.settled("the limit orders")

	r.stand(true, 1_000_000, 1_010_000)
	asks = r.booked(true, 1_000_000, 1_010_000)
	buy := r.quote(OrderForm{Market: true, Lots: 2}, asks)
	if buy.Rate != 1_010_000 || !buy.Now {
		t.Errorf("market buy goes out as %+v", buy)
	}
	o, _ = r.place(buy)
	r.filled("market buy", o, "100.0", 1_000_000, 1_010_000)
	r.stand(false, 990_000, 980_000)
	bids = r.booked(false, 990_000, 980_000)
	o, _ = r.place(r.quote(OrderForm{Sell: true, Market: true, Lots: 2}, bids))
	r.filled("market sell", o, "100.0", 990_000, 980_000)
	r.settled("the market orders")

	// The book moves while the dialog is open.
	ids := r.stand(true, 1_000_000, 1_010_000)
	asks = r.booked(true, 1_000_000, 1_010_000)
	buy = r.quote(OrderForm{Market: true, Lots: 2}, asks)
	cancelBooked(t, r.cp, ids[1])
	left := r.stand(true, 1_020_000)
	r.booked(true, 1_000_000, 1_020_000)
	o, unmatched := r.place(buy)
	r.filled("market buy, one lot moved away", o, "50.0", 1_000_000)
	if unmatched {
		t.Error("a lot filled: core said nothing matched")
	}
	r.settled("the one lot")

	ids = r.stand(false, 990_000, 980_000)
	bids = r.booked(false, 990_000, 980_000)
	h.settle(t)
	varLocked := func() uint64 {
		bal, err := h.core.AssetBalance(mon.BipID)
		if err != nil {
			t.Fatal(err)
		}
		return bal.Locked
	}
	before := varLocked()
	sell := r.quote(OrderForm{Sell: true, Market: true, Lots: 2}, bids)
	cancelBooked(t, r.cp, ids[0])
	cancelBooked(t, r.cp, ids[1])
	left = append(left, r.stand(false, 900_000)...)
	r.booked(false, 900_000)
	o, unmatched = r.place(sell)
	if o.Status != OrderNoMatch || len(o.Matches) != 0 || !unmatched {
		t.Errorf("market sell, both lots moved away: status %v, %d matches, core said nothing matched: %v", o.Status, len(o.Matches), unmatched)
	}
	waitFor(t, "its coins unlocked", 30*time.Second, func() bool { return varLocked() == before })

	now, unmatched := r.place(r.quote(OrderForm{Lots: 1, Price: 1_000_000, Immediate: true}, r.booked(true, 1_020_000)))
	past, err := h.mgr.TradingPastOrders()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(past, func(p TradingOrder) bool { return p.ID == now.ID })
	if !unmatched || i < 0 || past[i].Status != OrderNoMatch {
		t.Errorf("immediate buy below the best ask: said so %v, in History at %d", unmatched, i)
	}

	// Skarb's lock after a send: the passphrase of the dialog opens the account.
	if _, err := h.send(t, 10_000_000, nil); err != nil {
		t.Fatalf("send: %v", err)
	}
	h.relock(t)
	id, err := h.mgr.TradingPlaceOrder(r.quote(OrderForm{Sell: true, Lots: 1, Price: 1_100_000}, r.booked(false, 900_000)), hStartup, nil)
	if err != nil {
		t.Fatalf("after Skarb's lock: %v", err)
	}
	if o := h.pastEpoch(t, id); o.Status != OrderBooked || openOrderCount(h.mgr) != 1 {
		t.Errorf("after Skarb's lock: status %v, %d open", o.Status, openOrderCount(h.mgr))
	}
	h.cancel(t, id)

	// An order of all VARDEX allows: read again at once, no lots are left, so
	// the form lets no second one out to pay for a split and be refused.
	f := OrderForm{Price: 500_000}
	most, err := h.mgr.TradingMostLots(m, f, nil)
	if err != nil || most.Lots == 0 || !most.ByVARDEX {
		t.Fatalf("most lots %+v, %v, want VARDEX's limit", most, err)
	}
	f.Lots = most.Lots
	if id, err = h.mgr.TradingPlaceOrder(r.quote(f, nil), hStartup, nil); err != nil {
		t.Fatalf("%d lots: %v", f.Lots, err)
	}
	if most, err = h.mgr.TradingMostLots(m, f, nil); err != nil || most.Lots != 0 || !most.ByVARDEX {
		t.Errorf("after an order of the most lots: %+v, %v, want none by VARDEX", most, err)
	}
	h.pastEpoch(t, id)
	h.cancel(t, id)
	for _, id := range left {
		cancelBooked(t, r.cp, id)
	}
}

// order reads one order, running or past.
func (h *tradingHarness) order(id string) (*TradingOrder, error) {
	c := h.mgr.runningCore()
	if c == nil {
		return nil, ErrTradingNotRunning
	}
	oid, err := hex.DecodeString(id)
	if err != nil {
		return nil, err
	}
	o, err := c.Order(oid)
	if err != nil {
		return nil, err
	}
	t := tradingOrder(dexNets[h.mgr.NetType()], o)
	return &t, nil
}
