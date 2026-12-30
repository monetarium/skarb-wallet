//go:build !android && !ios

package libwallet

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/calc"
	"decred.org/dcrdex/dex/encode"
	"decred.org/dcrdex/dex/order"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

const lot = 200e8 // the VAR markets' lot size

func varBTC() *TradingMarket {
	return &TradingMarket{Base: "VAR", Quote: "BTC", BaseID: mon.BipID, QuoteID: btc.BipID, LotSize: lot, RateStep: 1, ParcelSize: 4}
}

// orderCoreStub answers for core; a nil function is not expected to be called.
type orderCoreStub struct {
	orderCore
	maxBuy      func(rate uint64) uint64
	maxSell     uint64
	used, limit uint32
	limitErr    error
	allErr      error
	preOrder    func(*core.TradeForm) (*core.OrderEstimate, error)
	trade       func(pw string, f *core.TradeForm) (*core.Order, error)
	active, all []*core.Order
	err         error
	filter      *core.OrderFilter
	on          bool                         // Active
	states      map[uint32]*core.WalletState // open, unless set
}

func maxOrder(lots uint64) *core.MaxOrderEstimate {
	return &core.MaxOrderEstimate{Swap: &asset.SwapEstimate{Lots: lots}}
}

func (s *orderCoreStub) MaxBuy(_ string, _, _ uint32, rate uint64) (*core.MaxOrderEstimate, error) {
	if s.err != nil {
		return nil, s.err
	}
	return maxOrder(s.maxBuy(rate)), nil
}
func (s *orderCoreStub) MaxSell(string, uint32, uint32) (*core.MaxOrderEstimate, error) {
	return maxOrder(s.maxSell), s.err
}
func (s *orderCoreStub) TradingLimits(string) (uint32, uint32, error) {
	return s.used, s.limit, s.limitErr
}
func (s *orderCoreStub) PreOrder(f *core.TradeForm) (*core.OrderEstimate, error) {
	return s.preOrder(f)
}
func (s *orderCoreStub) Trade(pw []byte, f *core.TradeForm) (*core.Order, error) {
	return s.trade(string(pw), f)
}
func (s *orderCoreStub) ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error) {
	return map[string][]*core.Order{"host": s.active, "other": {{ID: dex.Bytes{99}}}}, nil, s.err
}
func (s *orderCoreStub) Active() bool { return s.on }
func (s *orderCoreStub) WalletState(id uint32) *core.WalletState {
	if st, set := s.states[id]; set {
		return st
	}
	return &core.WalletState{Running: true, Open: true}
}
func (s *orderCoreStub) Orders(f *core.OrderFilter) ([]*core.Order, error) {
	s.filter = f
	return s.all, s.allErr
}

// TestOrderFormAmounts: the order each kind goes out as and what it gives and
// gets, in whole atoms, and the most lots the form offers.
func TestOrderFormAmounts(t *testing.T) {
	m := varBTC()
	asks := []BookOrder{{123, lot}, {124, 2 * lot}}
	bids := []BookOrder{{2000, 2 * lot}, {240, 3 * lot}}
	ord := func(sell, now bool, rate uint64) NewOrder {
		return NewOrder{BaseID: mon.BipID, QuoteID: btc.BipID, Sell: sell, Now: now, Qty: 60_000_000_000, Rate: rate}
	}
	for _, c := range []struct {
		name string
		f    OrderForm
		step uint64
		side []BookOrder
		want OrderQuote
		ok   bool
	}{
		{"limit buy", OrderForm{Lots: 3, Price: 123}, 1, asks,
			OrderQuote{Order: ord(false, false, 123), Give: 73800, Get: 3 * lot}, true},
		{"limit buy, rate step 10", OrderForm{Lots: 3, Price: 129}, 10, asks,
			OrderQuote{Order: ord(false, false, 120), Give: 72000, Get: 3 * lot}, true},
		{"limit sell, immediate", OrderForm{Sell: true, Immediate: true, Lots: 3, Price: 240}, 1, bids,
			OrderQuote{Order: ord(true, true, 240), Give: 3 * lot, Get: 144000}, true},
		{"limit sell, rate step 10", OrderForm{Sell: true, Lots: 3, Price: 231}, 10, bids,
			OrderQuote{Order: ord(true, false, 240), Give: 3 * lot, Get: 144000}, true},
		{"market buy", OrderForm{Market: true, Lots: 3}, 1, asks,
			OrderQuote{Order: ord(false, true, 124), Give: 74200, GiveMost: 74400, Get: 3 * lot}, true},
		{"market sell", OrderForm{Sell: true, Market: true, Lots: 3}, 1, bids,
			OrderQuote{Order: ord(true, true, 240), Give: 3 * lot, Get: 848000, GetLeast: 144000}, true},
		{"market buy, a deeper book", OrderForm{Market: true, Lots: 3}, 1, append(asks[:2:2], BookOrder{900, 5 * lot}),
			OrderQuote{Order: ord(false, true, 124), Give: 74200, GiveMost: 74400, Get: 3 * lot}, true},
		{"market sell, a deeper book", OrderForm{Sell: true, Market: true, Lots: 3}, 1, append(bids[:2:2], BookOrder{1, 5 * lot}),
			OrderQuote{Order: ord(true, true, 240), Give: 3 * lot, Get: 848000, GetLeast: 144000}, true},
		{"market buy, 2 on offer", OrderForm{Market: true, Lots: 3}, 1, asks[1:], OrderQuote{Short: true, OnOffer: 2}, false},
		{"market sell, bids for 2", OrderForm{Sell: true, Market: true, Lots: 3}, 1, bids[:1], OrderQuote{Short: true, OnOffer: 2}, false},
		{"market, empty book", OrderForm{Market: true, Lots: 1}, 1, nil, OrderQuote{Short: true}, false},
		{"no lots", OrderForm{Price: 123}, 1, asks, OrderQuote{}, false},
		{"no price", OrderForm{Lots: 3}, 1, asks, OrderQuote{}, false},
		{"price under the step", OrderForm{Lots: 3, Price: 9}, 10, asks, OrderQuote{}, false},
		{"too many lots to count", OrderForm{Lots: math.MaxUint64 / 2, Price: 1}, 1, asks, OrderQuote{}, false},
		{"lots whose atoms wrap to a few", OrderForm{Lots: math.MaxUint64/uint64(lot) + 1, Price: 1}, 1, asks, OrderQuote{}, false},
		{"lots past what a coin can have", OrderForm{Lots: 500_000_000, Price: 1}, 1, asks, OrderQuote{}, false},
		{"more to give than a coin can have", OrderForm{Lots: 1, Price: 5e16}, 1, asks, OrderQuote{}, false},
		{"a market's sum past it", OrderForm{Market: true, Lots: 2}, 1, []BookOrder{{4e16, lot}, {4e16, lot}}, OrderQuote{Short: true, OnOffer: 1}, false},
		{"too large to give", OrderForm{Lots: 1000, Price: math.MaxInt64}, 1, asks, OrderQuote{}, false},
	} {
		m.RateStep = c.step
		if q, ok := m.OrderQuote(c.f, c.side); q != c.want || ok != c.ok {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, q, ok, c.want, c.ok)
		}
	}
	m.RateStep = 1

	for _, v := range [][2]uint64{{123, 3 * lot}, {1, 1}, {99_999_999, 1}, {math.MaxInt64, 1e8}, {7_777_777_777, 123_456_789_012}} {
		if got, ok := quoteAtoms(v[0], v[1]); !ok || got != calc.BaseToQuote(v[0], v[1]) {
			t.Errorf("%d at %d: %d %v, core has %d", v[1], v[0], got, ok, calc.BaseToQuote(v[0], v[1]))
		}
	}

	funds20 := func(uint64) uint64 { return 20 }
	for _, c := range []struct {
		name  string
		core  orderCoreStub
		f     OrderForm
		side  []BookOrder
		want  uint64
		limit bool
	}{
		// 3 lots at 123 and 2 at 124: the figure is not that of the typed lots.
		{"market buy, 1 typed", orderCoreStub{maxBuy: func(r uint64) uint64 { return 126 - r }, limit: 9}, OrderForm{Market: true, Lots: 1}, asks, 2, false},
		{"market buy, 3 typed", orderCoreStub{maxBuy: func(r uint64) uint64 { return 126 - r }, limit: 9}, OrderForm{Market: true, Lots: 3}, asks, 2, false},
		{"market buy, all on offer", orderCoreStub{maxBuy: funds20, limit: 9}, OrderForm{Market: true}, asks, 3, false},
		{"market buy, next level funds none of it", orderCoreStub{maxBuy: func(r uint64) uint64 { return 1 }, limit: 9}, OrderForm{Market: true}, asks, 1, false},
		{"market buy, no asks", orderCoreStub{maxBuy: funds20, limit: 9}, OrderForm{Market: true}, nil, 0, false},
		{"limit buy under the best ask", orderCoreStub{maxBuy: funds20, limit: 2}, OrderForm{Price: 122}, asks, 8, true},
		{"limit buy at it", orderCoreStub{maxBuy: funds20, limit: 2}, OrderForm{Price: 123}, asks, 4, true},
		{"under it, 1 parcel used", orderCoreStub{maxBuy: funds20, limit: 2, used: 1}, OrderForm{Price: 122}, asks, 4, true},
		{"at it, 1 parcel used", orderCoreStub{maxBuy: funds20, limit: 2, used: 1}, OrderForm{Price: 123}, asks, 2, true},
		{"more used than the limit", orderCoreStub{maxBuy: funds20, limit: 2, used: 3}, OrderForm{Price: 122}, asks, 0, true},
		{"immediate under it", orderCoreStub{maxBuy: funds20, limit: 2}, OrderForm{Price: 122, Immediate: true}, asks, 4, true},
		{"sell over the best bid", orderCoreStub{maxSell: 20, limit: 2}, OrderForm{Sell: true, Price: 2001}, bids, 8, true},
		{"sell at it", orderCoreStub{maxSell: 20, limit: 2}, OrderForm{Sell: true, Price: 2000}, bids, 4, true},
		{"market buy, by VARDEX", orderCoreStub{maxBuy: funds20, limit: 1}, OrderForm{Market: true}, asks, 2, true},
		{"market sell, by VARDEX", orderCoreStub{maxSell: 20, maxBuy: func(uint64) uint64 { return 1 }, limit: 1}, OrderForm{Sell: true, Market: true}, bids, 2, true},
		{"sell with no price yet", orderCoreStub{maxSell: 20, limit: 2}, OrderForm{Sell: true}, bids, 8, true},
		{"the wallet and VARDEX alike", orderCoreStub{maxSell: 8, limit: 2}, OrderForm{Sell: true, Price: 2001}, bids, 8, false},
		{"sell, the wallet has less", orderCoreStub{maxSell: 3, limit: 2}, OrderForm{Sell: true, Price: 2001}, bids, 3, false},
	} {
		got, err := mostLots(&c.core, "host", m, c.f, c.side)
		if want := (MostLots{c.want, c.limit}); err != nil || got != want {
			t.Errorf("most lots, %s: %+v %v, want %+v", c.name, got, err, want)
		}
	}
	for _, none := range []string{`var wallet MaxOrder error: error parsing unspent outputs: insufficient funds. 0 VAR available to spend in account "trading"`, "var wallet MaxOrder error: no funds available"} {
		if got, err := mostLots(&orderCoreStub{err: errors.New(none), limit: 2}, "host", m, OrderForm{Sell: true, Price: 1}, bids); err != nil || got != (MostLots{}) {
			t.Errorf("a sell with no VAR to spend: %+v %v, want 0 lots by the wallet", got, err)
		}
	}
	failed := errors.New("no fee rate")
	for _, f := range []OrderForm{{Market: true}, {Price: 1}, {Sell: true}} {
		if _, err := mostLots(&orderCoreStub{err: failed}, "host", m, f, asks); !errors.Is(err, failed) {
			t.Errorf("%+v: %v, want core's error", f, err)
		}
	}
	if _, err := mostLots(&orderCoreStub{maxSell: 3, limitErr: failed}, "host", m, OrderForm{Sell: true, Price: 1}, asks); !errors.Is(err, failed) {
		t.Errorf("no limit read: %v, want core's error", err)
	}
	for n := 1; ; n++ { // whichever question fails
		asked := 0
		_, err := mostMarketBuy(asks, lot, func(uint64) (uint64, error) {
			if asked++; asked == n {
				return 0, failed
			}
			return 0, nil
		})
		if asked < n {
			if n < 3 {
				t.Errorf("%d questions, want one or more and the last one again", asked)
			}
			break
		}
		if !errors.Is(err, failed) {
			t.Errorf("question %d fails: %v, want core's error", n, err)
		}
	}

	// Core's rate for a limit buy is that of the order, on the rate step.
	m.RateStep = 10
	var at uint64
	if _, err := mostLots(&orderCoreStub{maxBuy: func(r uint64) uint64 { at = r; return 1 }, limit: 2}, "host", m, OrderForm{Price: 129}, nil); err != nil || at != 120 {
		t.Errorf("asked at %d, %v, want 120", at, err)
	}
	m.RateStep = 1
}

// TestLimitFirstPrice: the best price of the other side, else the last
// trade's, else none; on the market's rate step, a sell's rounded up.
func TestLimitFirstPrice(t *testing.T) {
	m := varBTC()
	m.RateStep = 10
	if got := m.FirstPrice(false, nil); got != 0 {
		t.Errorf("no book, no trades: %d", got)
	}
	m.Spot = &TradingSpot{Rate: 1234}
	for sell, want := range map[bool]uint64{false: 1230, true: 1240} {
		if got := m.FirstPrice(sell, nil); got != want {
			t.Errorf("the last trade's, sell %v: %d, want %d", sell, got, want)
		}
		if got := m.FirstPrice(sell, []BookOrder{{1250, lot}, {1260, lot}}); got != 1250 {
			t.Errorf("the best, sell %v: %d, want 1250", sell, got)
		}
	}
}

// TestRoundRate: an order is never worse than the price typed: a sell's goes up
// to the rate step, a buy's down; and the lowest price is held against that.
func TestRoundRate(t *testing.T) {
	const top = math.MaxUint64
	for _, c := range []struct{ step, price, buy, sell uint64 }{
		{1000, 100_999, 100_000, 101_000},
		{1000, 100_001, 100_000, 101_000},
		{1000, 101_000, 101_000, 101_000},
		{1000, 999, 0, 1000},
		{1000, 0, 0, 0},
		{0, 1234, 1234, 1234},
		{1, 1234, 1234, 1234},
		{1000, top, top - 615, 0}, // no step above it
		{1000, top - 1615, top - 1615, top - 1615},
		{1000, top - 1000, top - 1615, top - 615},
	} {
		m := &TradingMarket{RateStep: c.step}
		if buy, sell := m.roundRate(c.price, false), m.roundRate(c.price, true); buy != c.buy || sell != c.sell {
			t.Errorf("%d at step %d: buy %d, sell %d; want %d and %d", c.price, c.step, buy, sell, c.buy, c.sell)
		}
	}

	m := &TradingMarket{RateStep: 1000, MinPrice: 2000}
	for _, c := range []struct {
		price     uint64
		sell, low bool
	}{
		{1800, true, false}, {1800, false, true},
		{1000, true, true}, {999, false, true}, {999, true, true},
		{2000, true, false}, {2000, false, false}, {2999, false, false},
		{0, true, false}, {0, false, false}, {top, true, false},
	} {
		if got := m.PriceTooLow(OrderForm{Sell: c.sell, Price: c.price}, OrderQuote{}); got != c.low {
			t.Errorf("%d, sell %v: too low %v", c.price, c.sell, got)
		}
	}

	// A sell typed over the best bid goes out a step above it, and does not fill.
	m = &TradingMarket{RateStep: 1000}
	bids := []BookOrder{{Rate: 5000, Qty: lot}}
	for price, want := range map[uint64]bool{4001: true, 5000: true, 5001: false} {
		if got := m.CountsTwice(OrderForm{Sell: true, Price: price}, bids); got != want {
			t.Errorf("a sell at %d against a bid at 5000: counted twice %v", price, got)
		}
	}
	// Nor does one that only its rounding takes over a bid left off the step.
	if m.CountsTwice(OrderForm{Sell: true, Price: 5200}, []BookOrder{{Rate: 5500, Qty: lot}}) {
		t.Error("a sell typed at 5200, out at 6000, against a bid at 5500: counted twice")
	}
}

// TestOrderFeesCore: core's worst case; an estimate that comes back empty is
// asked again with a split, which the order then keeps; a second empty one is
// a failure, never a fee of 0. The order is asked about as it is placed.
func TestOrderFeesCore(t *testing.T) {
	o := NewOrder{BaseID: mon.BipID, QuoteID: btc.BipID, Now: true, Qty: 3 * lot, Rate: 124}
	full := &core.OrderEstimate{
		Swap:   &asset.PreSwap{Estimate: &asset.SwapEstimate{RealisticWorstCase: 7, RealisticBestCase: 5, MaxFees: 9}},
		Redeem: &asset.PreRedeem{Estimate: &asset.RedeemEstimate{RealisticWorstCase: 3, RealisticBestCase: 2}},
	}
	empty := &core.OrderEstimate{Swap: &asset.PreSwap{}, Redeem: full.Redeem}
	var asked []*core.TradeForm
	answer := func(ests ...*core.OrderEstimate) *orderCoreStub {
		asked = nil
		return &orderCoreStub{preOrder: func(f *core.TradeForm) (*core.OrderEstimate, error) {
			asked = append(asked, f)
			return ests[len(asked)-1], nil
		}}
	}
	form := &core.TradeForm{Host: "host", IsLimit: true, Base: mon.BipID, Quote: btc.BipID, Qty: 3 * lot, Rate: 124, TifNow: true}

	got, err := orderFees(answer(full), "host", o)
	if want := (OrderFees{o, 7, 9, 3}); err != nil || got != want || len(asked) != 1 || !reflect.DeepEqual(asked[0], form) {
		t.Errorf("%+v %v, asked %+v", got, err, asked)
	}

	sell := o
	sell.Sell, sell.Now = true, false
	sellForm := *form
	sellForm.Sell, sellForm.TifNow = true, false
	if got := sell.tradeForm("host"); !reflect.DeepEqual(got, &sellForm) {
		t.Errorf("a booked sell goes to core as %+v", got)
	}

	split := o
	split.Split = true
	got, err = orderFees(answer(empty, full), "host", o)
	if want := (OrderFees{split, 7, 9, 3}); err != nil || got != want || asked[1].Options["swapsplit"] != "true" {
		t.Errorf("empty, then with a split: %+v %v", got, err)
	}
	var placed *core.TradeForm
	id, err := placeOrder(&orderCoreStub{trade: func(pw string, f *core.TradeForm) (*core.Order, error) {
		if pw != "pass" {
			t.Errorf("password %q", pw)
		}
		placed = f
		return &core.Order{ID: dex.Bytes{0xab, 1}}, nil
	}}, new(atomic.Bool), "host", got.Order, "pass")
	if err != nil || id != "ab01" || !reflect.DeepEqual(placed, asked[1]) {
		t.Errorf("placed %+v as %q (%v), estimated %+v", placed, id, err, asked[1])
	}

	if got, err := orderFees(answer(empty, empty), "host", o); !errors.Is(err, ErrTradingInsufficientFunds) || got != (OrderFees{}) || len(asked) != 2 {
		t.Errorf("empty twice: %+v %v after %d questions", got, err, len(asked))
	}

	// Core would trade unchecked with no password while its wallets are open.
	unasked := &orderCoreStub{trade: func(string, *core.TradeForm) (*core.Order, error) { return nil, errors.New("reached core") }}
	if _, err := placeOrder(unasked, new(atomic.Bool), "host", o, ""); !errors.Is(err, ErrStartupPassphraseRequired) {
		t.Errorf("no password: %v", err)
	}
	refused := errors.New("new order request with DEX server failed: timed out")
	if _, err := placeOrder(&orderCoreStub{trade: func(string, *core.TradeForm) (*core.Order, error) { return nil, refused }}, new(atomic.Bool), "host", o, "pass"); !errors.Is(err, refused) {
		t.Errorf("no answer: %v, want core's own words", err)
	}
}

// TestMatchStateLines: a match's words by side and by what is on record, and
// its two times.
func TestMatchStateLines(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	coin := func(id string) *core.Coin { return &core.Coin{StringID: id} }
	rec := func(side order.MatchSide, st order.MatchStatus, active, revoked bool, on string) *core.Match {
		m := &core.Match{MatchID: encode.RandomBytes(32), Side: side, Status: st, Active: active, Revoked: revoked, Stamp: uint64(at.UnixMilli())}
		for _, c := range strings.Fields(on) {
			switch c {
			case "swap":
				m.Swap = coin("s")
			case "counterswap":
				m.CounterSwap = coin("cs")
			case "redeem":
				m.Redeem = coin("r")
			case "counterredeem":
				m.CounterRedeem = coin("cr")
			case "refund":
				m.Refund = coin("rf")
			case "unsent":
				m.SwapUnsent = true
			}
		}
		return m
	}
	const mk, tk = order.Maker, order.Taker
	for _, c := range []struct {
		name string
		m    *core.Match
		want MatchState
	}{
		{"maker matched", rec(mk, order.NewlyMatched, true, false, ""), MatchMatched},
		{"taker matched", rec(tk, order.NewlyMatched, true, false, ""), MatchMatched},
		{"maker's swap", rec(mk, order.MakerSwapCast, true, false, "swap"), MatchYourSwap},
		{"taker sees it", rec(tk, order.MakerSwapCast, true, false, "counterswap"), MatchTheirSwap},
		{"taker's swap", rec(tk, order.TakerSwapCast, true, false, "swap counterswap"), MatchYourSwap},
		{"maker sees it", rec(mk, order.TakerSwapCast, true, false, "swap counterswap"), MatchTheirSwap},
		{"maker redeemed", rec(mk, order.MakerRedeemed, true, false, "swap counterswap redeem"), MatchYouRedeemed},
		// Core says MatchComplete once its server took the redeem.
		{"maker redeemed, complete to core", rec(mk, order.MatchComplete, true, false, "swap counterswap redeem"), MatchYouRedeemed},
		{"taker sees the redeem", rec(tk, order.MakerRedeemed, true, false, "swap counterswap counterredeem"), MatchTheyRedeemed},
		{"the same, revoked", rec(tk, order.MakerRedeemed, true, true, "swap counterswap counterredeem"), MatchTheyRedeemed},
		{"taker redeemed", rec(tk, order.MatchComplete, true, false, "swap counterswap counterredeem redeem"), MatchYouRedeemed},
		{"both redeemed, for the maker", rec(mk, order.MatchComplete, true, false, "swap counterswap redeem counterredeem"), MatchComplete},
		{"maker's redeem confirmed", rec(mk, order.MatchConfirmed, false, false, "swap counterswap redeem"), MatchRedeemConfirmed},
		{"taker's redeem confirmed", rec(tk, order.MatchConfirmed, false, false, "swap counterswap counterredeem redeem"), MatchRedeemConfirmed},
		{"revoked, nothing sent", rec(mk, order.NewlyMatched, false, true, ""), MatchRevoked},
		{"revoked, waits for the refund", rec(mk, order.MakerSwapCast, true, true, "swap"), MatchRevoked},
		{"maker core gave up on", rec(mk, order.MatchConfirmed, false, true, "swap counterswap"), MatchRevoked},
		{"taker's refund", rec(tk, order.TakerSwapCast, true, true, "swap counterswap refund"), MatchRefundSent},
		{"taker's, confirmed", rec(tk, order.TakerSwapCast, false, true, "swap counterswap refund"), MatchRefunded},
		{"maker's refund", rec(mk, order.MakerSwapCast, false, true, "swap refund"), MatchRefunded},
		{"maker's swap not sent", rec(mk, order.MakerSwapCast, true, false, "swap unsent"), MatchMatched},
		{"taker's swap not sent", rec(tk, order.TakerSwapCast, true, false, "swap counterswap unsent"), MatchTheirSwap},
		{"not sent, revoked", rec(tk, order.TakerSwapCast, true, true, "swap counterswap unsent"), MatchRevoked},
		{"not sent, but redeemed", rec(tk, order.MakerRedeemed, true, true, "swap counterswap counterredeem unsent"), MatchTheyRedeemed},
	} {
		m := tradingMatch(dex.Mainnet, c.m)
		if got := m.State(nil); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}

	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	var none time.Time
	for _, c := range []struct {
		name               string
		m                  *core.Match
		now                time.Time
		redeemBy, refundAt time.Time
	}{
		{"maker", rec(mk, order.MakerSwapCast, true, false, "swap"), at, h(7), h(20)},
		{"maker at 8 h", rec(mk, order.MakerSwapCast, true, false, "swap"), h(8), none, h(20)},
		{"taker", rec(tk, order.TakerSwapCast, true, false, "swap counterswap"), at, h(20), h(8)},
		{"taker, swap not out", rec(tk, order.MakerSwapCast, true, false, "counterswap"), at, h(20), none},
		{"taker, the maker redeemed", rec(tk, order.MakerRedeemed, true, false, "swap counterswap counterredeem"), h(9), h(20), none},
		{"maker redeemed", rec(mk, order.MakerRedeemed, true, false, "swap counterswap redeem"), at, h(7), none},
		{"maker, revoked before the taker's swap", rec(mk, order.MakerSwapCast, true, true, "swap"), at, none, h(20)},
		{"taker's refund sent", rec(tk, order.TakerSwapCast, true, true, "swap counterswap refund"), h(9), h(20), none},
		{"over", rec(mk, order.MatchConfirmed, false, false, "swap counterswap redeem"), at, none, none},
		// Its coins are held until then, and it can be out.
		{"swap not sent", rec(mk, order.MakerSwapCast, true, false, "swap unsent"), at, h(7), h(20)},
		// By then core has mostly given its coins back.
		{"swap not sent, past the refund's time", rec(tk, order.TakerSwapCast, true, true, "swap counterswap unsent"), h(9), h(20), none},
	} {
		m := tradingMatch(dex.Mainnet, c.m)
		if by, from := m.Times(c.now); !by.Equal(c.redeemBy) || !from.Equal(c.refundAt) {
			t.Errorf("%s: redeem by %v, refund from %v; want %v and %v", c.name, by, from, c.redeemBy, c.refundAt)
		}
	}
}

// coreNote is a note as core's formatDetails words it: core puts its templates
// in the message package's catalog. The arguments are those of core's callers.
func coreNote(t *testing.T, topic db.Topic, stamp time.Time, args ...any) *db.Notification {
	t.Helper()
	text := message.NewPrinter(language.AmericanEnglish).Sprintf(string(topic), args...)
	if text == string(topic) || strings.Contains(text, "%!") {
		t.Fatalf("%s: core has no such template, or it takes other arguments: %q", topic, text)
	}
	n := db.NewNotification(core.NoteTypeOrder, topic, "", text, db.ErrorLevel)
	n.TimeStamp = uint64(stamp.UnixMilli())
	return &n
}

// TestOrderNotes: each line shows on its own order while it applies, from the
// notes core stores, in core's words, however many came later.
func TestOrderNotes(t *testing.T) {
	at := time.Now().Add(-30 * time.Hour) // past every lock time
	id, other := dex.Bytes(encode.RandomBytes(32)).String(), dex.Bytes(encode.RandomBytes(32)).String()
	matchID := dex.Bytes(encode.RandomBytes(32))
	tok := func(id string) string { return "{{{order|" + id + "}}}" }
	why := errors.New("why")
	const refund = "4f7c5d0e:1"
	texts := func(id string) map[OrderTopic][]any {
		return map[OrderTopic][]any{
			NoteRefundNotConfirmed: {"BTC", refund, tok(id), "BTC"},
			NoteSwapSpent:          {"BTC", tok(id), "BTC"},
			NoteRefundFailure:      {"0.1", "BTC", tok(id)},
			NoteMatchesRefunded:    {"0.1", "BTC", tok(id)},
			NoteAuditRefused:       {tok(id), why},
			NoteMatchRefused:       {tok(id), "host", why},
			NoteSwapRefunded:       {matchID.String()[:8], tok(id)},
			NoteRedemptionError:    {"0.1", "BTC", tok(id)},
			NoteSwapSendError:      {"0.1", "BTC", tok(id)},
			NoteMatchRecoveryError: {"btc", "c:0", id, why}, // the ID with no token around it
		}
	}
	// The topics are core's.
	for ours, core := range map[OrderTopic]db.Topic{
		NoteRefundNotConfirmed: core.TopicRefundNotConfirmed, NoteSwapSpent: core.TopicSwapSpent,
		NoteRefundFailure: core.TopicRefundFailure, NoteMatchesRefunded: core.TopicMatchesRefunded,
		NoteAuditRefused: core.TopicAuditRefused, NoteMatchRefused: core.TopicMatchRefused,
		NoteSwapRefunded: core.TopicSwapRefunded, NoteRedemptionError: core.TopicRedemptionError,
		NoteSwapSendError: core.TopicSwapSendError, NoteMatchRecoveryError: core.TopicMatchRecoveryError,
	} {
		if string(ours) != string(core) {
			t.Errorf("%s: core has %s", ours, core)
		}
	}
	noted := func(ts ...OrderTopic) (notes []*db.Notification) {
		for i, topic := range ts {
			notes = append(notes, coreNote(t, db.Topic(topic), at.Add(time.Duration(i+1)*time.Minute), texts(id)[topic]...))
		}
		for i := range 1000 {
			notes = append(notes, coreNote(t, core.TopicRefundFailure, at.Add(time.Hour+time.Duration(i)*time.Second), "1", "LTC", tok(other)))
		}
		return notes
	}
	mk := func(maker, active, revoked bool, swap, counter, redeem, counterRedeem, refundCoin string) TradingMatch {
		return TradingMatch{ID: matchID.String(), Maker: maker, Active: active, Revoked: revoked, Swap: swap, CounterSwap: counter,
			Redeem: redeem, CounterRedeem: counterRedeem, Refund: refundCoin, RedeemBy: at.Add(20 * time.Hour), RefundFrom: at.Add(8 * time.Hour)}
	}
	unsent := func(m TradingMatch) TradingMatch { m.SwapUnsent = true; return m }
	coreStarted.Store(time.Now().UnixMilli())
	waits := mk(false, true, true, "s", "c", "", "", "")
	ahead := mk(true, true, false, "s", "c", "", "", "")
	ahead.RedeemBy = time.Now().Add(time.Hour)
	aheadRevoked := ahead
	aheadRevoked.Revoked = true
	aheadNoSwap := ahead
	aheadNoSwap.CounterSwap = ""
	early := waits
	early.RefundFrom = time.Now().Add(time.Hour)
	aheadTaker, aheadMaker := early, early
	aheadTaker.Revoked, aheadMaker.Revoked = false, false
	aheadMaker.Maker, aheadMaker.CounterSwap = true, ""
	for _, c := range []struct {
		name  string
		notes []OrderTopic
		m     TradingMatch
		want  []OrderTopic
	}{
		{"no notes", nil, waits, nil},
		{"refund failed", []OrderTopic{NoteRefundFailure}, waits, []OrderTopic{NoteRefundFailure}},
		{"it went out", []OrderTopic{NoteRefundFailure, NoteMatchesRefunded}, mk(false, true, true, "s", "c", "", "", refund), nil},
		{"lost, not sent again", []OrderTopic{NoteMatchesRefunded, NoteRefundFailure}, mk(false, true, true, "s", "c", "", "", refund), []OrderTopic{NoteRefundFailure}},
		{"refunded", []OrderTopic{NoteMatchesRefunded, NoteRefundFailure}, mk(false, false, true, "s", "c", "", "", refund), nil},
		{"swap spent", []OrderTopic{NoteSwapSpent}, mk(true, false, true, "s", "", "", "", ""), []OrderTopic{NoteSwapSpent}},
		{"swap spent, refund found", []OrderTopic{NoteSwapSpent}, mk(true, false, true, "s", "", "", "", refund), nil},
		{"check failed, taker", []OrderTopic{NoteAuditRefused}, mk(false, true, false, "", "", "", "", ""), []OrderTopic{NoteAuditRefused}},
		{"then their swap passed", []OrderTopic{NoteAuditRefused}, mk(false, true, false, "", "c", "", "", ""), nil},
		{"check failed, maker", []OrderTopic{NoteAuditRefused}, mk(true, true, false, "s", "", "", "", ""), []OrderTopic{NoteAuditRefused}},
		{"match refused", []OrderTopic{NoteMatchRefused}, mk(true, false, false, "s", "c", "r", "", ""), []OrderTopic{NoteMatchRefused}},
		{"taker's redeem failed", []OrderTopic{NoteRedemptionError}, mk(false, true, true, "s", "c", "", "cr", ""), []OrderTopic{NoteRedemptionError}},
		{"it went out later", []OrderTopic{NoteRedemptionError}, mk(false, true, true, "s", "c", "r", "cr", ""), nil},
		{"maker's redeem failed", []OrderTopic{NoteRedemptionError}, ahead, []OrderTopic{NoteRedemptionError}},
		{"the same, revoked", []OrderTopic{NoteRedemptionError}, aheadRevoked, []OrderTopic{NoteRedemptionError}},
		{"not found again, in an earlier run", []OrderTopic{NoteMatchRecoveryError}, mk(false, true, true, "s", "c", "", "cr", ""), nil},
		// The server's word alone gives a maker their redeem.
		{"maker's refund failed, with their redeem on record", []OrderTopic{NoteRefundFailure}, mk(true, true, true, "s", "c", "", "cr", ""), []OrderTopic{NoteRefundFailure}},
		{"swap spent, redeemed", []OrderTopic{NoteSwapSpent}, mk(true, false, false, "s", "c", "r", "", ""), nil},
		{"swap spent by their redeem", []OrderTopic{NoteSwapSpent}, mk(false, false, false, "s", "c", "", "cr", ""), nil},
		{"swap spent, before the refund's time", []OrderTopic{NoteSwapSpent}, early, nil},
		{"no swap to refund", []OrderTopic{NoteRefundFailure}, mk(false, true, true, "", "c", "", "", ""), nil},
		{"refund failed, over", []OrderTopic{NoteRefundFailure}, mk(false, false, true, "s", "c", "", "", ""), nil},
		{"taker's redeem failed, over", []OrderTopic{NoteRedemptionError}, mk(false, false, true, "s", "c", "", "cr", ""), nil},
		{"taker, no redeem to follow", []OrderTopic{NoteRedemptionError}, mk(false, true, false, "s", "c", "", "", ""), nil},
		{"maker, no swap to redeem", []OrderTopic{NoteRedemptionError}, aheadNoSwap, nil},
		{"swap not sent, over", []OrderTopic{NoteSwapSendError}, mk(true, false, false, "", "", "", "", ""), nil},
		{"swap not sent, revoked", []OrderTopic{NoteSwapSendError}, mk(true, true, true, "", "", "", "", ""), nil},
		{"taker before the maker's swap", []OrderTopic{NoteSwapSendError}, mk(false, true, false, "", "", "", "", ""), nil},
		{"past the deadline", []OrderTopic{NoteRedemptionError}, mk(true, true, false, "s", "c", "", "", ""), nil},
		{"swap not sent", []OrderTopic{NoteSwapSendError}, mk(true, true, false, "", "", "", "", ""), []OrderTopic{NoteSwapSendError}},
		{"taker's not sent", []OrderTopic{NoteSwapSendError}, mk(false, true, false, "", "c", "", "", ""), []OrderTopic{NoteSwapSendError}},
		{"sent", []OrderTopic{NoteSwapSendError}, mk(true, true, false, "s", "", "", "", ""), nil},
		{"revoked", []OrderTopic{NoteSwapSendError}, mk(true, false, true, "", "", "", "", ""), nil},
		// On record and not known as sent: told with no note too, as after a kill.
		{"maker's on record, not sent", nil, unsent(aheadMaker), []OrderTopic{NoteSwapSendError}},
		{"taker's, with a note", []OrderTopic{NoteSwapSendError}, unsent(aheadTaker), []OrderTopic{NoteSwapSendError}},
		{"past its time, core has not looked", []OrderTopic{NoteSwapSendError}, unsent(mk(false, true, false, "s", "c", "", "", "")), []OrderTopic{MatchSwapUnsent}},
		{"the same, revoked before its lock time", []OrderTopic{NoteSwapSendError}, unsent(early), []OrderTopic{MatchSwapUnsent}},
		{"past it, the refund sent", nil, unsent(mk(false, true, true, "s", "c", "", "", refund)), nil},
		{"past it, no refund to fail", []OrderTopic{NoteRefundFailure, NoteSwapSpent}, unsent(waits), []OrderTopic{MatchSwapUnsent}},
		{"not sent, but redeemed", nil, unsent(mk(false, true, true, "s", "c", "", "cr", "")), nil},
		{"given up", nil, unsent(mk(true, false, true, "s", "", "", "", "")), nil},
	} {
		o := TradingOrder{ID: id, Matches: []TradingMatch{c.m}}
		all := noted(c.notes...)
		if got := o.Lines(orderNotes(all, id), time.Now()); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
		third := dex.Bytes(encode.RandomBytes(32)).String()
		if got := orderNotes(all, third); len(got) != 0 {
			t.Errorf("%s: %d notes on another order", c.name, len(got))
		}
	}

	now := time.Now()
	for _, c := range []struct {
		name  string
		notes []OrderTopic
		of    []TradingMatch
		want  []OrderTopic
	}{
		{"the second not sent", nil, []TradingMatch{mk(true, true, false, "s", "", "", "", ""), unsent(aheadMaker)}, []OrderTopic{NoteSwapSendError}},
		{"one can still be sent, one failed", nil, []TradingMatch{unsent(aheadMaker), unsent(waits)}, []OrderTopic{NoteSwapSendError, MatchSwapUnsent}},
		{"one on record, one not made", []OrderTopic{NoteSwapSendError}, []TradingMatch{unsent(aheadMaker), mk(true, true, false, "", "", "", "", "")}, []OrderTopic{NoteSwapSendError}},
	} {
		o := TradingOrder{ID: id, Matches: c.of}
		if got := o.Lines(orderNotes(noted(c.notes...), id), now); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	notRun := TradingOrder{Past: true, Matches: []TradingMatch{unsent(aheadMaker)}}
	if got := notRun.Lines(nil, now); len(got) != 0 {
		t.Errorf("not sent, in an order core does not run: %v", got)
	}
	stuck := TradingOrder{Matches: []TradingMatch{mk(false, true, true, "s", "c", "", "cr", "")}}
	recovery := orderNotes([]*db.Notification{coreNote(t, core.TopicMatchRecoveryError, now.Add(time.Minute), texts(id)[NoteMatchRecoveryError]...)}, id)
	if got := stuck.Lines(recovery, now); !slices.Equal(got, []OrderTopic{NoteMatchRecoveryError}) {
		t.Errorf("not found again in this run: %v", got)
	}
	stuck.Matches[0].Redeem = "r"
	if got := stuck.Lines(recovery, now); len(got) != 0 {
		t.Errorf("then redeemed: %v", got)
	}

	stuck.Matches[0].Redeem = ""
	for name, m := range map[string]TradingMatch{
		"over":                mk(false, false, true, "s", "c", "", "cr", ""),
		"no swap to check":    mk(false, true, true, "s", "", "", "", ""),
		"refunded in the end": mk(false, true, true, "s", "c", "", "", refund),
	} {
		o := TradingOrder{Matches: []TradingMatch{m}}
		if got := o.Lines(recovery, now); len(got) != 0 {
			t.Errorf("not found again, %s: %v", name, got)
		}
	}
	// Core lists the newest first: the last of a topic is what counts.
	before := coreNote(t, core.TopicMatchRecoveryError, now.Add(-time.Hour), texts(id)[NoteMatchRecoveryError]...)
	if got := stuck.Lines(append(recovery[:1:1], orderNotes([]*db.Notification{before}, id)...), now); len(got) != 1 {
		t.Errorf("in this run and in one before: %v", got)
	}

	// Any match of the order, and the line once.
	two := TradingOrder{Matches: []TradingMatch{mk(false, false, false, "s", "c", "r", "cr", ""), waits}}
	failedRefund := orderNotes(noted(NoteRefundFailure), id)
	if got := two.Lines(failedRefund, now); !slices.Equal(got, []OrderTopic{NoteRefundFailure}) {
		t.Errorf("the second match's refund failed: %v", got)
	}
	two.Matches[0] = waits
	if got := two.Lines(failedRefund, now); !slices.Equal(got, []OrderTopic{NoteRefundFailure}) {
		t.Errorf("both matches' refunds failed: %v, want one line", got)
	}

	// On the match the note names, in place of core's "confirmed".
	redeemed := mk(false, false, false, "s", "c", "r", "cr", "")
	redeemed.Confirmed = true
	refunded := mk(false, false, true, "s", "c", "", "", refund)
	notes := orderNotes(noted(NoteSwapRefunded, NoteRefundNotConfirmed), id)
	if got := redeemed.State(notes); got != MatchSwapRefunded {
		t.Errorf("they refunded first: %d", got)
	}
	unnamed := mk(false, false, true, "s", "c", "", "", "")
	unnamed.ID = other
	if got := unnamed.State(notes); got != MatchRevoked {
		t.Errorf("no refund, with a note on another match's: %d", got)
	}
	good := orderNotes([]*db.Notification{coreNote(t, core.TopicRedemptionConfirmed, now, matchID.String()[:matchTokenLen], tok(id))}, id)
	if got := redeemed.State(good); len(good) != 1 || got != MatchRedeemConfirmed {
		t.Errorf("a redeem confirmed, as %d notes say: %d", len(good), got)
	}
	refunded.ID = other
	if got := refunded.State(notes); got != MatchRefundNotConfirmed {
		t.Errorf("refund not confirmed: %d", got)
	}
	refunded.Refund = "other:0"
	if got := refunded.State(notes); got != MatchRefunded {
		t.Errorf("another match's refund: %d", got)
	}

	// Only a stored note that names the order asks for a new read.
	feed, done, told := make(chan core.Notification), make(chan struct{}), make(chan struct{}, 9)
	ended := make(chan struct{})
	go func() { watchNotes(feed, done, id, func() { told <- struct{}{} }); close(ended) }()
	poke := db.NewNotification(core.NoteTypeOrder, core.TopicSwapsInitiated, "", tok(id), db.Poke)
	feed <- &core.OrderNote{Notification: poke}
	feed <- &core.OrderNote{Notification: *coreNote(t, core.TopicRefundFailure, at, "1", "BTC", tok(other))}
	feed <- &core.OrderNote{Notification: *coreNote(t, core.TopicRefundFailure, at, "1", "BTC", tok(id))}
	close(done)
	<-ended
	if len(told) != 1 {
		t.Errorf("%d changes told, want 1", len(told))
	}
}

// TestOrderLists: which orders are open and which are history, their status
// and which can be canceled.
func TestOrderLists(t *testing.T) {
	n := byte(0)
	mkOrd := func(st order.OrderStatus, tif order.TimeInForce, filled uint64, cancelling bool, active ...bool) *core.Order {
		n++
		o := &core.Order{ID: dex.Bytes{n}, BaseID: mon.BipID, QuoteID: btc.BipID, Status: st, TimeInForce: tif, Rate: 124,
			Qty: 2 * lot, Filled: filled, Cancelling: cancelling, Stamp: uint64(n) * 1000, Type: order.LimitOrderType}
		for _, a := range active {
			o.Matches = append(o.Matches, &core.Match{MatchID: encode.RandomBytes(32), Qty: lot, Rate: 124, Active: a})
		}
		return o
	}
	const st, im = order.StandingTiF, order.ImmediateTiF
	cases := []struct {
		o        *core.Order
		open     bool
		status   OrderStatus
		settling bool
		cancel   bool
	}{
		{mkOrd(order.OrderStatusEpoch, st, 0, false), true, OrderPending, false, false},
		{mkOrd(order.OrderStatusBooked, st, 0, false), true, OrderBooked, false, true},
		{mkOrd(order.OrderStatusBooked, st, lot, false, true), true, OrderBooked, true, true},
		{mkOrd(order.OrderStatusBooked, st, 0, true), true, OrderCanceling, false, false},
		{mkOrd(order.OrderStatusBooked, st, lot, true, true), true, OrderCanceling, true, false},
		{mkOrd(order.OrderStatusExecuted, im, 2*lot, false, false, true), true, OrderExecuted, true, false},
		{mkOrd(order.OrderStatusRevoked, st, lot, false, true), true, OrderRevoked, true, false},
		{mkOrd(order.OrderStatusCanceled, st, 2*lot, false, true), true, OrderCanceled, true, false},
		{mkOrd(order.OrderStatusCanceled, st, 2*lot, false, false), false, OrderCanceled, false, false},
		{mkOrd(order.OrderStatusRevoked, st, 0, false), false, OrderRevoked, false, false},
		{mkOrd(order.OrderStatusExecuted, st, 2*lot, false, false, false), false, OrderExecuted, false, false},
		{mkOrd(order.OrderStatusExecuted, im, 0, false), false, OrderNoMatch, false, false},
	}
	stub := &orderCoreStub{}
	var wantOpen, wantPast []string
	for _, c := range cases {
		stub.all = append(stub.all, c.o)
		if c.open {
			stub.active = append(stub.active, c.o)
			wantOpen = append([]string{c.o.ID.String()}, wantOpen...)
		} else {
			wantPast = append([]string{c.o.ID.String()}, wantPast...)
		}
		got := tradingOrder(dex.Mainnet, c.o)
		if got.Status != c.status || got.Settling != c.settling || got.Cancelable() != c.cancel || got.Immediate != (c.o.TimeInForce == im) {
			t.Errorf("order %s: %+v, want status %d, settling %v, cancel %v", c.o.ID, got, c.status, c.settling, c.cancel)
		}
	}
	ids := func(ords []TradingOrder) (out []string) {
		for _, o := range ords {
			out = append(out, o.ID)
		}
		return out
	}
	open, err := openOrders(stub, dex.Mainnet, "host", nil)
	if err != nil || !slices.Equal(ids(open), wantOpen) {
		t.Errorf("open %v %v, want %v", ids(open), err, wantOpen)
	}
	past, err := pastOrders(stub, dex.Mainnet, "host")
	if err != nil || !slices.Equal(ids(past), wantPast) {
		t.Errorf("past %v %v, want %v", ids(past), err, wantPast)
	}
	// Booked on record, with a wallet core did not open: no cancel.
	lone := &orderCoreStub{all: []*core.Order{cases[1].o}}
	if past, err = pastOrders(lone, dex.Mainnet, "host"); err != nil || len(past) != 1 || past[0].Status != OrderBooked || past[0].Cancelable() {
		t.Errorf("booked, not run by core: %+v %v, want it with no cancel", past, err)
	}
	first := open[len(open)-1]
	first.Status, first.Filled, first.Settled = 0, "", ""
	if want := (TradingOrder{ID: "01", Base: "VAR", Quote: "BTC", Rate: 124, Qty: 2 * lot, Placed: time.UnixMilli(1000)}); !reflect.DeepEqual(first, want) {
		t.Errorf("%+v, want %+v", first, want)
	}
	mixed := mkOrd(order.OrderStatusExecuted, im, 2*lot, false, true, false)
	mixed.Sell = true
	mixed.Matches[1].Status = order.MatchConfirmed
	if got := tradingOrder(dex.Mainnet, mixed); !got.Sell || got.Filled != "100.0" || got.Settled != "50.0" || got.Matches[0].ID != mixed.Matches[0].MatchID.String() {
		t.Errorf("a sell, one of its two matches settled: %+v", got)
	}
	twins := []*core.Order{mkOrd(order.OrderStatusBooked, st, 0, false), mkOrd(order.OrderStatusBooked, st, 0, false)}
	twins[1].Stamp = twins[0].Stamp
	for range 2 {
		if got := tradingOrders(dex.Mainnet, twins, nil); got[0].ID > got[1].ID {
			t.Errorf("two orders of one time: %q", ids(got))
		}
		slices.Reverse(twins)
	}
	failed := errors.New("db closed")
	for name, c := range map[string]*orderCoreStub{"open": {err: failed}, "all": {allErr: failed}} {
		if got, err := pastOrders(c, dex.Mainnet, "host"); !errors.Is(err, failed) || got != nil {
			t.Errorf("history, the read of %s fails: %v %v", name, got, err)
		}
	}
	if got, err := openOrders(&orderCoreStub{err: failed}, dex.Mainnet, "host", nil); !errors.Is(err, failed) || got != nil {
		t.Errorf("open, a failed read: %v %v", got, err)
	}
	if f := stub.filter; f.N != 0 || !slices.Equal(f.Hosts, []string{"host"}) || len(f.Statuses) != 0 {
		t.Errorf("history asked with %+v, want every order of the host", f)
	}
	if got := matchableOrders(map[string][]*core.Order{"host": stub.active}); got != 5 {
		t.Errorf("%d orders the server can still match, want 5", got)
	}
	placing := new(AssetsManager)
	placing.dex.placing.Store(true)
	for want, mgr := range map[int]*AssetsManager{5: new(AssetsManager), 6: placing} {
		if got := mgr.readOpenTrades(stub); got.orders != want {
			t.Errorf("%d open orders for the warning, want %d", got.orders, want)
		}
	}

	// The part a cancel took is not filled, and the cancel is no match.
	o := mkOrd(order.OrderStatusCanceled, st, 2*lot, false, false)
	o.Matches = append(o.Matches, &core.Match{IsCancel: true, Qty: lot})
	if got := tradingOrder(dex.Mainnet, o); got.Filled != "50.0" || len(got.Matches) != 1 {
		t.Errorf("half filled, then canceled: filled %s%%, %d matches", got.Filled, len(got.Matches))
	}
}

// TestOrdersNoCore: with no DEX client running, or one busy starting or
// stopping, every call says so at once.
func TestOrdersNoCore(t *testing.T) {
	mgr := &AssetsManager{}
	calls := map[string]func() error{
		"most lots": func() error { _, err := mgr.TradingMostLots(varBTC(), OrderForm{}, nil); return err },
		"fees":      func() error { _, err := mgr.TradingOrderFees(NewOrder{}); return err },
		"place":     func() error { _, err := mgr.TradingPlaceOrder(NewOrder{}, "pass", nil); return err },
		"cancel":    func() error { return mgr.TradingCancelOrder("00") },
		"open":      func() error { _, err := mgr.TradingOpenOrders(); return err },
		"past":      func() error { _, err := mgr.TradingPastOrders(); return err },
		"notes":     func() error { _, err := mgr.TradingOrderNotes("00"); return err },
		"watch":     func() error { _, err := mgr.WatchTradingOrderNotes("00", nil); return err },
		"wallets":   func() error { _, err := mgr.TradingWalletsReady(varBTC()); return err },
	}
	check := func(when string) {
		for name, call := range calls {
			if err := call(); !errors.Is(err, ErrTradingNotRunning) {
				t.Errorf("%s, %s: %v", when, name, err)
			}
		}
		if n := openOrderCount(mgr); n != 0 {
			t.Errorf("%s: %d open orders", when, n)
		}
	}
	check("none")
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	check("busy")
}

// TestOrderEndsUnmatched: only core's own note that nothing matched, on this
// order, says so; an order that went on to a match, or core's silence, does not.
func TestOrderEndsUnmatched(t *testing.T) {
	id := dex.Bytes{1}
	note := func(topic db.Topic, id dex.Bytes, st order.OrderStatus) core.Notification {
		return &core.OrderNote{Notification: db.NewNotification(core.NoteTypeOrder, topic, "", "", db.Data), Order: &core.Order{ID: id, Status: st}}
	}
	other := note(core.TopicNoMatch, dex.Bytes{2}, order.OrderStatusExecuted)
	inEpoch := note(core.TopicBuyOrderPlaced, id, order.OrderStatusEpoch)
	noOrder := &core.OrderNote{Notification: db.NewNotification(core.NoteTypeOrder, core.TopicOrderLoaded, "", "", db.Data)}
	for _, c := range []struct {
		name  string
		notes []core.Notification
		want  bool
	}{
		{"nothing matched", []core.Notification{noOrder, inEpoch, other, note(core.TopicNoMatch, id, order.OrderStatusExecuted)}, true},
		{"matched", []core.Notification{inEpoch, note(core.TopicBuyMatchesMade, id, order.OrderStatusExecuted), note(core.TopicNoMatch, id, order.OrderStatusExecuted)}, false},
		{"another order's", []core.Notification{other}, false},
		{"silence", nil, false},
	} {
		feed := make(chan core.Notification, 9)
		for _, n := range c.notes {
			feed <- n
		}
		if got := endedUnmatched(feed, id.String(), 50*time.Millisecond); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// TestOneOrderAtATime: while core has not returned from an order, a second is
// refused, from whatever page it comes.
func TestOneOrderAtATime(t *testing.T) {
	var placing atomic.Bool
	trades := 0
	stub := new(orderCoreStub)
	stub.trade = func(string, *core.TradeForm) (*core.Order, error) {
		if trades++; trades > 2 {
			t.Fatal("a second order reached core")
		}
		if _, err := placeOrder(stub, &placing, "host", NewOrder{}, "pass"); !errors.Is(err, ErrTradingOrderOut) || !placing.Load() {
			t.Errorf("a second order: %v, placing %v", err, placing.Load())
		}
		return nil, errors.New("refused")
	}
	for n := 1; n <= 2; n++ { // a refusal lets the next one out
		if _, err := placeOrder(stub, &placing, "host", NewOrder{}, "pass"); err == nil || placing.Load() || trades != n {
			t.Errorf("order %d: %v, placing %v, %d orders to core", n, err, placing.Load(), trades)
		}
	}
}

// TestWalletsReady: an order waits for either wallet of its market, VAR's
// first; one with no peers is not ready, however synced it was.
func TestWalletsReady(t *testing.T) {
	st := func(running, synced bool, progress float32, peers uint32) *core.WalletState {
		return &core.WalletState{Running: running, Synced: synced, SyncProgress: progress, PeerCount: peers}
	}
	ready := st(true, true, 1, 3)
	for _, c := range []struct {
		name     string
		vr, btcW *core.WalletState
		syncOff  bool
		want     WalletWait
	}{
		{"both ready", ready, ready, false, WalletWait{}},
		{"both syncing", st(true, false, 0.426, 3), st(true, false, 0, 3), false, WalletWait{"VAR", WalletSyncing, 42}},
		{"VAR's sync off", st(true, false, 0, 0), st(true, false, 0, 3), true, WalletWait{"VAR", WalletSyncOff, 0}},
		{"BTC syncing", ready, st(true, false, 0, 3), false, WalletWait{"BTC", WalletSyncing, 0}},
		{"BTC nearly synced", ready, st(true, false, 1, 3), false, WalletWait{"BTC", WalletSyncing, 99}},
		{"BTC with no peers", ready, st(true, true, 1, 0), false, WalletWait{"BTC", WalletSyncing, -1}},
		{"BTC not opened", ready, st(false, false, 0, 0), false, WalletWait{"BTC", WalletNotOpened, 0}},
		{"no BTC wallet", ready, nil, false, WalletWait{"BTC", WalletNotLoaded, 0}},
	} {
		got := walletsReady(varBTC(), func(id uint32) *core.WalletState {
			if id == mon.BipID {
				return c.vr
			}
			return c.btcW
		}, c.syncOff)
		if got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// TestOrderCalls: the calls that go to core itself. A refused order says so,
// whatever its kind, and lets the next one out; two reads at once both find
// core; an order's notes are found behind any number of later ones; an order
// being placed counts as open.
func TestOrderCalls(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.params.DB.Set(appConfigBucketName, tradingWalletKey, 1); err != nil { // trading is on
		t.Fatal(err)
	}
	if err := os.MkdirAll(mgr.dexDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := bolt.NewDB(filepath.Join(mgr.dexDir(), "dexc.db"), dex.Disabled)
	if err != nil {
		t.Fatal(err)
	}
	store.(*bolt.BoltDB).NoSync = true // hundreds of notes, a commit each
	id, now := dex.Bytes(encode.RandomBytes(32)).String(), time.Now()
	save := func(n *db.Notification) {
		if err := store.SaveNotification(n); err != nil {
			t.Fatal(err)
		}
	}
	save(coreNote(t, core.TopicRefundFailure, now.Add(-time.Hour), "1", "BTC", id))
	save(coreNote(t, core.TopicSendUnclear, now.Add(-time.Hour), "ltc", "tx2"))
	for i := range penaltyNotes + 1 {
		save(coreNote(t, core.TopicRefundFailure, now.Add(time.Duration(i)*time.Second), "1", "BTC", "another"))
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	store.Run(ctx) // closes it

	mgr.dex.sends.set(btc.BipID, "tx1") // core could not store its note
	begun := time.Now().UnixMilli()
	if _, err := mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	if tx, err := mgr.TradingUnclearSend("BTC"); tx != "tx1" || err != nil {
		t.Errorf("a send to check, once core started again: %q, %v", tx, err)
	}
	if tx, err := mgr.TradingUnclearSend("LTC"); tx != "tx2" || err != nil {
		t.Errorf("a send to check from core's database, behind %d later notes: %q, %v", penaltyNotes+1, tx, err)
	}
	if err := mgr.TradingSendChecked("LTC", "tx2"); err != nil {
		t.Error(err)
	}
	if tx, err := mgr.TradingUnclearSend("LTC"); tx != "" || err != nil {
		t.Errorf("once checked: %q, %v", tx, err)
	}
	if at := coreStarted.Load(); at < begun || at > time.Now().UnixMilli() {
		t.Errorf("the client's start is kept as %d, not between %d and now", at, begun)
	}
	if notes, err := mgr.TradingOrderNotes(id); err != nil || len(notes) != 1 {
		t.Errorf("behind %d later notes: %d found, %v", penaltyNotes+1, len(notes), err)
	}
	for _, now := range []bool{false, true} {
		if got, err := mgr.TradingPlaceOrder(NewOrder{BaseID: mon.BipID, QuoteID: btc.BipID, Now: now, Qty: lot, Rate: 124}, "pass", nil); err == nil || got != "" || errors.Is(err, ErrTradingOrderOut) {
			t.Errorf("an order core refuses, now %v: %q, %v", now, got, err)
		}
	}
	if n := openOrderCount(mgr); n != 0 {
		t.Errorf("%d open orders with none placed", n)
	}
	mgr.dex.placing.Store(true)
	if n := openOrderCount(mgr); n != 1 {
		t.Errorf("%d open orders while one is being placed", n)
	}
	if _, err := mgr.TradingPlaceOrder(NewOrder{BaseID: mon.BipID, QuoteID: btc.BipID, Qty: lot, Rate: 124}, "pass", nil); !errors.Is(err, ErrTradingOrderOut) {
		t.Errorf("a second order while one is being placed: %v", err)
	}
	mgr.dex.mu.RLock()
	defer mgr.dex.mu.RUnlock()
	if mgr.runningCore() == nil {
		t.Error("two reads at once: the second finds no client")
	}
}

// TestOrderRefusals: core's refusal for funds is one the pages can name.
func TestOrderRefusals(t *testing.T) {
	short := fmt.Errorf("funding: %w", asset.ErrInsufficientBalance)
	stub := &orderCoreStub{
		preOrder: func(*core.TradeForm) (*core.OrderEstimate, error) { return nil, short },
		trade:    func(string, *core.TradeForm) (*core.Order, error) { return nil, short },
	}
	if _, err := orderFees(stub, "host", NewOrder{}); !errors.Is(err, ErrTradingInsufficientFunds) {
		t.Errorf("the fees: %v", err)
	}
	if _, err := placeOrder(stub, new(atomic.Bool), "host", NewOrder{}, "pass"); !errors.Is(err, ErrTradingInsufficientFunds) {
		t.Errorf("the order: %v", err)
	}
}
