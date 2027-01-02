//go:build !android && !ios

package libwallet

import (
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestRedeemBy: Orders' redeem deadline, from the match time and the
// network's lock times: a maker redeems by the taker's lock time less 1/8 of
// it, a taker by the maker's lock time.
func TestRedeemBy(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	stamp := uint64(at.UnixMilli())
	for _, tc := range []struct {
		net  dex.Network
		side order.MatchSide
		want time.Duration
	}{
		{dex.Mainnet, order.Maker, 7 * time.Hour},
		{dex.Mainnet, order.Taker, 20 * time.Hour},
		{dex.Testnet, order.Maker, 3*time.Hour + 30*time.Minute},
		{dex.Testnet, order.Taker, 10 * time.Hour},
	} {
		if got := redeemBy(tc.net, tc.side, stamp); !got.Equal(at.Add(tc.want)) {
			t.Errorf("%s %s: redeem by %v, want %v", tc.net, tc.side, got, at.Add(tc.want))
		}
	}
}

// TestOwnStepDue: the strike line shows only while the next step is the
// user's own swap or redeem, never once the match is revoked.
func TestOwnStepDue(t *testing.T) {
	due := map[order.MatchSide]map[order.MatchStatus]bool{
		order.Maker: {order.NewlyMatched: true, order.TakerSwapCast: true},
		order.Taker: {order.MakerSwapCast: true, order.MakerRedeemed: true},
	}
	for _, side := range []order.MatchSide{order.Maker, order.Taker} {
		for st := order.NewlyMatched; st <= order.MatchConfirmed; st++ {
			if got := ownStepDue(&core.Match{Side: side, Status: st}); got != due[side][st] {
				t.Errorf("%s at %s: due %v, want %v", side, st, got, due[side][st])
			}
			if ownStepDue(&core.Match{Side: side, Status: st, Revoked: true}) {
				t.Errorf("%s at %s, revoked: due", side, st)
			}
		}
	}
}

// TestActiveMatchRows: one row per active match, cancel matches and finished
// ones left out.
func TestActiveMatchRows(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	stamp := uint64(at.UnixMilli())
	orders := map[string][]*core.Order{"host": {
		{BaseSymbol: "var", QuoteSymbol: "btc", Type: order.LimitOrderType, Sell: true, Matches: []*core.Match{
			{Active: true, Side: order.Maker, Status: order.NewlyMatched, Qty: 200e8, Stamp: stamp},
			{Active: false, Side: order.Maker, Status: order.MatchConfirmed, Qty: 400e8, Stamp: stamp},
			{Active: true, IsCancel: true, Qty: 600e8, Stamp: stamp},
		}},
		{BaseSymbol: "var", QuoteSymbol: "ltc", Type: order.MarketOrderType, Matches: []*core.Match{
			{Active: true, Side: order.Taker, Status: order.NewlyMatched, Qty: 800e8, Stamp: stamp},
		}},
		{BaseSymbol: "var", QuoteSymbol: "btc", Type: order.LimitOrderType, Matches: []*core.Match{
			{Active: true, Side: order.Taker, Status: order.MakerSwapCast, Qty: 100e8, Stamp: stamp},
		}},
		// The user's swap is out: it can be refunded from its lock time on.
		{BaseSymbol: "var", QuoteSymbol: "btc", Type: order.LimitOrderType, Matches: []*core.Match{
			{Active: true, Side: order.Maker, Status: order.MakerSwapCast, Qty: 700e8, Stamp: stamp, Swap: &core.Coin{StringID: "s"}},
		}},
		// The taker refunded, and the maker's redemption can still beat it.
		{BaseSymbol: "var", QuoteSymbol: "btc", Type: order.LimitOrderType, Matches: []*core.Match{
			{Active: true, Side: order.Taker, Status: order.TakerSwapCast, Qty: 300e8, Stamp: stamp, Refund: &core.Coin{StringID: "r"}},
		}},
		// The maker's redemption beat the refund: core cleared it, to redeem.
		{BaseSymbol: "var", QuoteSymbol: "btc", Type: order.LimitOrderType, Matches: []*core.Match{
			{Active: true, Side: order.Taker, Status: order.MakerRedeemed, Revoked: true, Qty: 500e8, Stamp: stamp, CounterSwap: &core.Coin{StringID: "c"}},
		}},
		{BaseSymbol: "var", QuoteSymbol: "btc", Type: order.LimitOrderType}, // booked, no match
	}}
	got := activeMatchRows(dex.Mainnet, orders, at, (&orderCoreStub{}).WalletState)
	want := []ActiveMatch{
		{Base: "VAR", Quote: "BTC", Limit: true, Sell: true, Qty: 200e8, RedeemBy: at.Add(7 * time.Hour), OwnStepDue: true},
		{Base: "VAR", Quote: "LTC", Qty: 800e8, RedeemBy: at.Add(20 * time.Hour)},
		{Base: "VAR", Quote: "BTC", Limit: true, Qty: 100e8, RedeemBy: at.Add(20 * time.Hour), OwnStepDue: true},
		{Base: "VAR", Quote: "BTC", Limit: true, Qty: 700e8, RedeemBy: at.Add(7 * time.Hour), RefundFrom: at.Add(20 * time.Hour)},
		{Base: "VAR", Quote: "BTC", Limit: true, Qty: 300e8, RedeemBy: at.Add(20 * time.Hour), RefundSent: true},
		{Base: "VAR", Quote: "BTC", Limit: true, Qty: 500e8, RedeemBy: at.Add(20 * time.Hour)},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d: %+v, want %+v", i, got[i], want[i])
		}
	}
}

func activeMatches(mgr *AssetsManager) []ActiveMatch { matches, _ := mgr.OpenTrades(); return matches }

func openOrderCount(mgr *AssetsManager) int { _, orders := mgr.OpenTrades(); return orders }

// TestOpenTradesBusyCore: core busy with an order, as in a cancel the server
// is slow to answer, is not waited for: the last read answers, and one order
// where that had none. The read that comes late is the next one's last.
func TestOpenTradesBusyCore(t *testing.T) {
	var d dexState
	release := make(chan struct{})
	slow := func(o openTrades) func() openTrades { return func() openTrades { <-release; return o } }
	quick := func(o openTrades) func() openTrades { return func() openTrades { return o } }
	check := func(when string, wait time.Duration, read func() openTrades, wantMatches, wantOrders int) {
		t.Helper()
		if m, n := d.openTradesWithin(wait, read); len(m) != wantMatches || n != wantOrders {
			t.Errorf("%s: %d matches and %d orders, want %d and %d", when, len(m), n, wantMatches, wantOrders)
		}
	}
	const wait = time.Millisecond
	check("busy, never read", wait, slow(openTrades{orders: 3}), 0, 1)
	close(release)
	for end := time.Now().Add(5 * time.Second); d.open.Load() == nil && time.Now().Before(end); time.Sleep(wait) {
	}
	release = make(chan struct{})
	defer close(release)
	check("busy, 3 orders before", wait, slow(openTrades{}), 0, 3)
	check("read", time.Minute, quick(openTrades{matches: make([]ActiveMatch, 1)}), 1, 0)
	check("busy, a match before", wait, slow(openTrades{}), 1, 0)
	check("nothing open", time.Minute, quick(openTrades{}), 0, 0)
	check("busy, nothing before", wait, slow(openTrades{}), 0, 1)
}

// TestActiveMatchesNoCore: with no DEX client running, nothing is active.
func TestActiveMatchesNoCore(t *testing.T) {
	mgr := &AssetsManager{}
	if got := activeMatches(mgr); got != nil {
		t.Fatalf("no core: %+v", got)
	}
}

// TestActiveMatchesBusy: a DEX client busy starting or stopping holds its
// lock, up to the minutes a stop can take; the query does not wait on it.
func TestActiveMatchesBusy(t *testing.T) {
	mgr := &AssetsManager{}
	mgr.dex.mu.Lock()
	defer mgr.dex.mu.Unlock()
	got := make(chan []ActiveMatch, 1)
	go func() { got <- activeMatches(mgr) }()
	select {
	case m := <-got:
		if m != nil {
			t.Fatalf("busy client: %+v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("OpenTrades waits on a busy DEX client")
	}
}

// TestShutdownStopsDEX pins what the network switch relies on, true before
// step 6: Shutdown returns only once the DEX client has stopped, and none
// starts after it. The switch shuts the current AssetsManager down before the
// start page starts the new network's client.
func TestShutdownStopsDEX(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	coreStarted.Store(0)
	if _, err := mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	if coreStarted.Load() == 0 {
		t.Error("the DEX client's start is not kept")
	}
	// A client that runs with trading off has nothing the user could cancel.
	mgr.dex.placing.Store(true)
	if n := openOrderCount(mgr); n != 0 {
		t.Errorf("%d open orders with trading off", n)
	}
	done := mgr.dex.done
	mgr.Shutdown()
	select {
	case <-done:
	default:
		t.Fatal("the DEX client still runs after Shutdown")
	}
	if _, err := mgr.startDEX(); err == nil {
		t.Fatal("a DEX client started after Shutdown")
	}
}
