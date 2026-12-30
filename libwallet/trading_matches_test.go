//go:build !android && !ios

package libwallet

import (
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/mon"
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
	for side, st := range map[order.MatchSide]order.MatchStatus{order.Maker: order.MakerSwapCast, order.Taker: order.TakerSwapCast} {
		for at := order.NewlyMatched; at <= order.MatchConfirmed; at++ {
			if got, want := ownStepDue(&core.Match{Side: side, Status: at, SwapUnsent: true}), due[side][at] || at == st; got != want {
				t.Errorf("%s at %s, swap on record and not sent: due %v, want %v", side, at, got, want)
			}
		}
		if ownStepDue(&core.Match{Side: side, Status: st, SwapUnsent: true, Revoked: true}) {
			t.Errorf("%s, the same, revoked: due", side)
		}
	}
}

// TestOnlyRedeemLeftUnsent: a swap on record that is not known as sent still
// needs its wallet, until the maker's redeem shows that it was out.
func TestOnlyRedeemLeftUnsent(t *testing.T) {
	swap := &core.Coin{StringID: "s"}
	for _, c := range []struct {
		name string
		m    core.Match
		want bool
	}{
		{"sent", core.Match{Status: order.TakerSwapCast}, true},
		{"not sent", core.Match{Status: order.TakerSwapCast, SwapUnsent: true}, false},
		{"not sent, revoked", core.Match{Status: order.TakerSwapCast, SwapUnsent: true, Revoked: true}, false},
		{"the maker redeemed it", core.Match{Status: order.MakerRedeemed, SwapUnsent: true}, true},
	} {
		c.m.Active, c.m.Swap = true, swap
		if got := onlyRedeemLeft([]*core.Match{&c.m}); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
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

// TestMaySleep: the computer may sleep only with a swap that never got out, as far
// as Skarb knows, and that core will only give back the coins of.
func TestMaySleep(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	past := at.Add(21 * time.Hour) // past the maker's lock time
	open := &core.WalletState{Running: true, Open: true, Synced: true, PeerCount: 1}
	for _, c := range []struct {
		name   string
		change func(m *core.Match, st *core.WalletState, now *time.Time)
		want   bool
	}{
		{"never got out", func(*core.Match, *core.WalletState, *time.Time) {}, true},
		{"sent", func(m *core.Match, _ *core.WalletState, _ *time.Time) { m.SwapUnsent = false }, false},
		{"not revoked", func(m *core.Match, _ *core.WalletState, _ *time.Time) { m.Revoked = false }, false},
		{"before its lock time", func(_ *core.Match, _ *core.WalletState, now *time.Time) { *now = at.Add(19 * time.Hour) }, false},
		{"redeemed", func(m *core.Match, _ *core.WalletState, _ *time.Time) { m.Status = order.MakerRedeemed }, false},
		{"redeemed by both", func(m *core.Match, _ *core.WalletState, _ *time.Time) { m.Status = order.MatchComplete }, false},
		{"taker, past their lock times", func(m *core.Match, _ *core.WalletState, _ *time.Time) {
			m.Side, m.Status = order.Taker, order.TakerSwapCast
		}, true},
		// It may be out after all, and the maker's swap be the user's to redeem.
		{"taker, before the maker's", func(m *core.Match, _ *core.WalletState, now *time.Time) {
			m.Side, m.Status, *now = order.Taker, order.TakerSwapCast, at.Add(19*time.Hour)
		}, false},
		{"refund sent", func(m *core.Match, _ *core.WalletState, _ *time.Time) { m.Refund = &core.Coin{StringID: "f"} }, false},
		{"wallet with no peer", func(_ *core.Match, st *core.WalletState, _ *time.Time) { st.PeerCount = 0 }, false},
		{"wallet not synced", func(_ *core.Match, st *core.WalletState, _ *time.Time) { st.Synced = false }, false},
		{"wallet locked", func(_ *core.Match, st *core.WalletState, _ *time.Time) { st.Open = false }, false},
	} {
		m := &core.Match{Active: true, Revoked: true, SwapUnsent: true, Side: order.Maker, Status: order.MakerSwapCast, Swap: &core.Coin{StringID: "s"}, Stamp: uint64(at.UnixMilli())}
		st, now := *open, past
		c.change(m, &st, &now)
		o := &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, BaseSymbol: "var", QuoteSymbol: "btc", ReadyToTick: true, Matches: []*core.Match{m}}
		state := func(id uint32) *core.WalletState { // a buy pays in BTC
			if id == btc.BipID {
				return &st
			}
			return open
		}
		rows := activeMatchRows(dex.Mainnet, map[string][]*core.Order{"host": {o}}, now, state)
		if len(rows) != 1 || rows[0].MaySleep != c.want {
			t.Errorf("%s: %+v, want may sleep %v", c.name, rows, c.want)
		}
		if rows := activeMatchRows(dex.Mainnet, map[string][]*core.Order{"host": {o}}, now, nil); rows[0].MaySleep {
			t.Errorf("%s: no wallet state read, and it may sleep", c.name)
		}
	}
	// A sell pays in VAR.
	m := &core.Match{Active: true, Revoked: true, SwapUnsent: true, Side: order.Maker, Status: order.MakerSwapCast, Swap: &core.Coin{StringID: "s"}, Stamp: uint64(at.UnixMilli())}
	o := &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, BaseSymbol: "var", QuoteSymbol: "btc", Sell: true, ReadyToTick: true, Matches: []*core.Match{m}}
	for _, syncs := range []uint32{mon.BipID, btc.BipID} {
		rows := activeMatchRows(dex.Mainnet, map[string][]*core.Order{"host": {o}}, past, func(id uint32) *core.WalletState {
			st := *open
			st.Synced = id != syncs
			return &st
		})
		if len(rows) != 1 || rows[0].MaySleep != (syncs == btc.BipID) {
			t.Errorf("a sell, coin %d not synced: %+v", syncs, rows)
		}
	}
	locked := func(which uint32) func(uint32) *core.WalletState {
		return func(id uint32) *core.WalletState {
			st := *open
			st.Open = id != which
			return &st
		}
	}
	if rows := activeMatchRows(dex.Mainnet, map[string][]*core.Order{"host": {o}}, past, locked(mon.BipID)); len(rows) != 1 || rows[0].MaySleep {
		t.Errorf("a sell, VAR locked: %+v", rows)
	}
	o.ReadyToTick = false
	if rows := activeMatchRows(dex.Mainnet, map[string][]*core.Order{"host": {o}}, past, locked(btc.BipID)); len(rows) != 1 || rows[0].MaySleep || rows[0].OnHold == "" {
		t.Errorf("a sell on hold for BTC: %+v", rows)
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
