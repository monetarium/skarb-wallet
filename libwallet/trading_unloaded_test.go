//go:build !android && !ios

package libwallet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/client/db/bolt"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"
	ordertest "decred.org/dcrdex/dex/order/test"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestUnloadedWalletWithSwap: core cannot load its stored BTC and LTC wallets.
// The BTC one, whose keys a swap still needs, is neither moved aside nor made
// again; the LTC one, with a finished order only, is made again.
func TestUnloadedWalletWithSwap(t *testing.T) { testUnloadedWallet(t, false, false) }

// TestUnloadedWalletsBothWithSwap: with a swap on each, both stay as they are.
func TestUnloadedWalletsBothWithSwap(t *testing.T) { testUnloadedWallet(t, false, true) }

// TestUnloadedWalletWithSwapTurnOn: the same for a turn-on, with the wallets'
// folders gone, as core refuses to create a wallet over its files.
func TestUnloadedWalletWithSwapTurnOn(t *testing.T) { testUnloadedWallet(t, true, false) }

// TestUnloadedWalletsBothWithSwapTurnOn: the same with a swap on each.
func TestUnloadedWalletsBothWithSwapTurnOn(t *testing.T) { testUnloadedWallet(t, true, true) }

// TestUnloadedCoinAtStart: a start names the coin with the server out of reach
// too, and with trading stopped none is named.
func TestUnloadedCoinAtStart(t *testing.T) {
	mgr, _ := unloadedWallets(t, false, false, false)
	mgr.stopCore(false)
	if err := mgr.StartTrading(unloadedStartup, nil); err != nil {
		t.Fatal(err)
	}
	if mgr.dex.open.Load() == nil {
		t.Error("no read of what is open, for the start's warning to fall back on")
	}
	if got := mgr.TradingUnloadedCoins(); !slices.Equal(got, []string{"BTC"}) {
		t.Errorf("coins named %v, want BTC", got)
	}
	mgr.stopCore(false)
	if got := mgr.TradingUnloadedCoins(); len(got) != 0 {
		t.Errorf("coins named with trading stopped: %v", got)
	}
}

const unloadedStartup = "startup pass"

func testUnloadedWallet(t *testing.T, turnOn, ltcSwap bool) {
	mgr, c := unloadedWallets(t, turnOn, false, ltcSwap)
	appPW, assetdb := []byte(unloadedStartup), filepath.Join(mgr.dexDir(), "assetdb")
	both := map[uint32]*dex.Asset{btc.BipID: {}, ltc.BipID: {}}
	var err error
	kept := mgr.keepUnloaded(c)
	if turnOn {
		err = createNativeWallets(c, appPW, both, kept)
	} else {
		err = finishNativeWallets(c, appPW, mgr.dexDir(), both, kept)
	}
	if err != nil {
		t.Errorf("with a swap on the BTC wallet: %v", err)
	}
	if c.WalletState(btc.BipID) != nil {
		t.Error("a new BTC wallet over the one a swap needs")
	}
	if made := c.WalletState(ltc.BipID) != nil; made == ltcSwap {
		t.Errorf("a new LTC wallet: %v, with a swap that needs the old one: %v", made, ltcSwap)
	}
	if turnOn {
		return
	}
	if aside, _ := filepath.Glob(filepath.Join(assetdb, "btc-cut-*")); len(aside) != 0 {
		t.Errorf("the BTC wallet a swap needs was moved aside to %v", aside)
	}
	if aside, _ := filepath.Glob(filepath.Join(assetdb, "ltc-cut-*")); (len(aside) == 1) == ltcSwap || len(aside) > 1 {
		t.Errorf("the LTC wallet's old folder: moved aside to %v, with a swap that needs it: %v", aside, ltcSwap)
	}
}

// unloadedWallets is core started and logged in, its stored BTC and LTC wallets
// failing to load: BTC has a swap under way, LTC a finished order, or
// with ltcSwap a swap too. noFolders removes the two wallets' folders first;
// server leaves VARDEX in reach.
func unloadedWallets(t *testing.T, noFolders, server, ltcSwap bool) (*AssetsManager, *core.Core) {
	t.Helper()
	const spend = "spending pass"
	if !server {
		noServer(t)
	}
	appPW := []byte(unloadedStartup)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	if err := mgr.SetStartupPassphrase(unloadedStartup, sharedW.PassphraseTypePass); err != nil {
		t.Fatal(err)
	}
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)
	seed, err := mgr.DEXAppSeed(w.GetWalletID(), spend)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := tradingAccount(w, spend)
	if err != nil {
		t.Fatal(err)
	}
	dcrw := w.Internal().DCR
	mon.SetHostWallet(dcrw, hostSyncer{dcrw}, acct)
	c, err := mgr.startDEX()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.InitializeClient(appPW, &seed); err != nil {
		t.Fatal(err)
	}
	if err := c.Login(appPW); err != nil {
		t.Fatal(err)
	}
	if err := c.CreateWallet(appPW, []byte(spend), &core.WalletForm{AssetID: mon.BipID, Type: mon.WalletTypeHost, Config: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	both := map[uint32]*dex.Asset{btc.BipID: {}, ltc.BipID: {}}
	if err := createNativeWallets(c, appPW, both, nil); err != nil {
		t.Fatal(err)
	}
	for key, val := range map[string]any{tradingWalletKey: w.GetWalletID(), tradingDiscoveredKey: true} { // trading is on
		if err := mgr.params.DB.Set(appConfigBucketName, key, val); err != nil {
			t.Fatal(err)
		}
	}
	mgr.stopCore(false)

	store, err := bolt.NewDB(filepath.Join(mgr.dexDir(), "dexc.db"), dex.Disabled)
	if err != nil {
		t.Fatal(err)
	}
	matches := map[uint32]order.MatchStatus{btc.BipID: order.TakerSwapCast, ltc.BipID: order.MatchConfirmed}
	if ltcSwap {
		matches[ltc.BipID] = order.TakerSwapCast
	}
	for id, status := range matches {
		dw, err := store.Wallet((&db.Wallet{AssetID: id}).ID())
		if err != nil {
			t.Fatal(err)
		}
		dw.Type = "unknown"
		if err := store.UpdateWallet(dw); err != nil {
			t.Fatal(err)
		}
		storeOrder(t, store, id, order.OrderStatusExecuted, status)
	}
	ctx, stop := context.WithCancel(context.Background())
	stop()
	store.Run(ctx) // closes it
	assetdb := filepath.Join(mgr.dexDir(), "assetdb")
	if noFolders {
		for _, sym := range []string{"btc", "ltc"} {
			if err := os.RemoveAll(filepath.Join(assetdb, sym)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if c, err = mgr.startDEX(); err != nil {
		t.Fatal(err)
	}
	if err := c.Login(appPW); err != nil {
		t.Fatal(err)
	}
	for id := range both {
		if c.WalletState(id) != nil {
			t.Fatalf("core loaded the %s wallet of an unknown type", dex.BipIDSymbol(id))
		}
	}
	return mgr, c
}

// storeOrder stores a VAR limit order with one match, as core does.
func storeOrder(t *testing.T, store db.DB, quote uint32, status order.OrderStatus, match order.MatchStatus) order.OrderID {
	t.Helper()
	lo, _ := ordertest.RandomLimitOrder()
	lo.BaseAsset, lo.QuoteAsset = mon.BipID, quote
	host := vardexHosts[utils.Simulation]
	if err := store.UpdateOrder(&db.MetaOrder{Order: lo, MetaData: &db.OrderMetaData{
		Status: status, Host: host, Proof: db.OrderProof{DEXSig: []byte{1}},
	}}); err != nil {
		t.Fatal(err)
	}
	m := ordertest.RandomUserMatch()
	m.OrderID, m.Status = lo.ID(), match
	if err := store.UpdateMatch(&db.MetaMatch{UserMatch: m, MetaData: &db.MatchMetaData{
		DEX: host, Base: mon.BipID, Quote: quote, Stamp: uint64(time.Now().UnixMilli()),
		Proof: db.MatchProof{Auth: db.MatchAuth{InitSig: []byte{1}}, ContractData: []byte{1}},
	}}); err != nil {
		t.Fatal(err)
	}
	return lo.ID()
}

// TestUnloadedWithOrders: only a coin with no wallet is read; an order in an
// epoch, booked or with an active match keeps it, and so does a failed read.
func TestUnloadedWithOrders(t *testing.T) {
	ord := func(s order.OrderStatus, active ...bool) []*core.Order {
		o := &core.Order{Status: s}
		for _, a := range active {
			o.Matches = append(o.Matches, &core.Match{Active: a})
		}
		return []*core.Order{{Status: order.OrderStatusCanceled}, o}
	}
	gone := map[uint32]*core.WalletState{btc.BipID: nil}
	if ids := unloadedWithOrders(&orderCoreStub{states: map[uint32]*core.WalletState{mon.BipID: nil}, all: ord(order.OrderStatusBooked)}); !slices.Equal(ids, []uint32{mon.BipID}) {
		t.Errorf("VAR not loaded: kept %v", ids)
	}
	two := map[uint32]*core.WalletState{btc.BipID: nil, ltc.BipID: nil}
	if ids := unloadedWithOrders(&orderCoreStub{states: two, all: ord(order.OrderStatusBooked)}); !slices.Equal(ids, []uint32{btc.BipID, ltc.BipID}) {
		t.Errorf("BTC and LTC not loaded: kept %v", ids)
	}
	for _, c := range []struct {
		name string
		stub orderCoreStub
		kept bool
	}{
		{"every wallet loaded", orderCoreStub{allErr: errors.New("read")}, false},
		{"no order", orderCoreStub{states: gone}, false},
		{"in an epoch", orderCoreStub{states: gone, all: ord(order.OrderStatusEpoch)}, true},
		{"booked", orderCoreStub{states: gone, all: ord(order.OrderStatusBooked)}, true},
		{"executed, its second match active", orderCoreStub{states: gone, all: ord(order.OrderStatusExecuted, false, true)}, true},
		{"canceled, a match active", orderCoreStub{states: gone, all: ord(order.OrderStatusCanceled, true)}, true},
		{"finished", orderCoreStub{states: gone, all: ord(order.OrderStatusExecuted, false)}, false},
		{"the read failed", orderCoreStub{states: gone, allErr: errors.New("read")}, true},
	} {
		ids := unloadedWithOrders(&c.stub)
		if kept := slices.Equal(ids, []uint32{btc.BipID}); kept != c.kept || !kept && len(ids) != 0 {
			t.Errorf("%s: kept %v, want BTC %v", c.name, ids, c.kept)
		}
		if f := c.stub.filter; c.stub.states == nil && f != nil || f != nil && (!slices.Equal(f.Assets, []uint32{btc.BipID}) || f.N != 0 || len(f.Hosts)+len(f.Statuses) != 0) {
			t.Errorf("%s: read %+v, want every order of BTC, and none with its wallet loaded", c.name, f)
		}
	}
}

// TestOnHold: an order core is not ready to run is on hold for the first coin
// whose wallet is missing, not running or locked; with none such it is not.
func TestOnHold(t *testing.T) {
	open, locked, off := &core.WalletState{Running: true, Open: true}, &core.WalletState{Running: true}, &core.WalletState{Open: true}
	sent := new(core.Coin)
	for _, c := range []struct {
		name     string
		ready    bool
		base, qt *core.WalletState
		want     string
		sell     bool
		swap     *core.Coin // the user's, sent
		revoked  bool
		status   order.MatchStatus
	}{
		{name: "BTC closed, only the redeem of VAR left", ready: true, base: open, qt: off, swap: sent},
		{name: "BTC closed, a refund of BTC left", ready: true, base: open, qt: off, swap: sent, revoked: true, want: "BTC"},
		{name: "BTC closed, revoked after the maker's redeem", ready: true, base: open, qt: off, swap: sent, revoked: true, status: order.MakerRedeemed},
		{name: "BTC closed, revoked with the maker's swap out", ready: true, base: open, qt: off, swap: sent, revoked: true, status: order.MakerSwapCast, want: "BTC"},
		{name: "BTC closed, revoked with both swaps out", ready: true, base: open, qt: off, swap: sent, revoked: true, status: order.TakerSwapCast, want: "BTC"},
		{name: "BTC closed, a redeem of BTC left", ready: true, base: open, qt: off, sell: true, swap: sent, want: "BTC"},
		{name: "not ready, the redeem of VAR left", base: open, qt: off, swap: sent, want: "BTC"},
		{"running", true, open, open, "", false, nil, false, 0},
		{"running, BTC locked by a failed repair", true, open, locked, "BTC", false, nil, false, 0},
		{"running, BTC closed by a failed repair", true, open, off, "BTC", false, nil, false, 0},
		{"running, VAR closed", true, off, open, "", false, nil, false, 0},
		{"not ready, both open", false, open, open, "", false, nil, false, 0},
		{"quote not running", false, open, off, "BTC", false, nil, false, 0},
		{"quote back, but locked", false, open, locked, "BTC", false, nil, false, 0},
		{"quote not loaded", false, open, nil, "BTC", false, nil, false, 0},
		{"both", false, locked, off, "VAR", false, nil, false, 0},
	} {
		o := &core.Order{ID: dex.Bytes{1}, BaseID: mon.BipID, QuoteID: btc.BipID, BaseSymbol: "var", QuoteSymbol: "btc", ReadyToTick: c.ready, Sell: c.sell,
			Matches: []*core.Match{{Active: true, Swap: c.swap, Revoked: c.revoked, Status: c.status}}}
		stub := &orderCoreStub{active: []*core.Order{{ID: dex.Bytes{2}, BaseID: mon.BipID, QuoteID: ltc.BipID, ReadyToTick: true}, o}, all: []*core.Order{o}, states: map[uint32]*core.WalletState{mon.BipID: c.base, btc.BipID: c.qt}}
		stub.on = true
		mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
		for _, want := range []string{"", c.want} { // in the login, then after it
			orders, err := openOrders(stub, dex.Simnet, "host", mgr.openedWallets(stub))
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range orders {
				if mine := got.ID == o.ID.String(); mine && got.OnHold != want || !mine && got.OnHold != "" {
					t.Errorf("%s: order %s on hold for %q, want %q for %s", c.name, got.ID, got.OnHold, want, o.ID)
				}
			}
			if rows := mgr.readOpenTrades(stub).matches; len(rows) != 1 || rows[0].OnHold != want || rows[0].Repairable != (want == "BTC" && c.qt != nil) {
				t.Errorf("%s: rows %+v, want one on hold for %q, to repair with a wallet loaded", c.name, rows, want)
			}
			mgr.dex.unloaded.Store(&[]string{})
		}
	}
}

// TestOnHoldMatches: with the BTC wallet closed under a running order that pays
// BTC, the order is on hold unless each running match has only its redeem left;
// a match is told by its own state.
func TestOnHoldMatches(t *testing.T) {
	sent := new(core.Coin)
	left := func() *core.Match { return &core.Match{Active: true, Swap: sent} }
	unsent, refunding := &core.Match{Active: true}, &core.Match{Active: true, Swap: sent, Refund: sent}
	over, cancel := new(core.Match), &core.Match{Active: true, IsCancel: true}
	for _, c := range []struct {
		name    string
		matches []*core.Match
		order   string
		rows    []string
	}{
		{"none", nil, "BTC", nil},
		{"only ended ones", []*core.Match{over, cancel}, "BTC", nil},
		{"one redeem left, others ended", []*core.Match{over, cancel, left()}, "", []string{""}},
		{"one redeem left, one not sent", []*core.Match{left(), unsent}, "BTC", []string{"", "BTC"}},
		{"one not sent, one redeem left", []*core.Match{unsent, left()}, "BTC", []string{"BTC", ""}},
		{"a refund sent", []*core.Match{refunding}, "BTC", []string{"BTC"}},
	} {
		o := &core.Order{ID: dex.Bytes{1}, BaseID: mon.BipID, QuoteID: btc.BipID, BaseSymbol: "var", QuoteSymbol: "btc", ReadyToTick: true, Matches: c.matches}
		stub := &orderCoreStub{active: []*core.Order{o}, all: []*core.Order{o}, states: map[uint32]*core.WalletState{mon.BipID: {Running: true, Open: true}, btc.BipID: {Open: true}}}
		stub.on = true
		mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
		mgr.dex.unloaded.Store(&[]string{})
		orders, err := openOrders(stub, dex.Simnet, "host", mgr.openedWallets(stub))
		if err != nil || len(orders) != 1 || orders[0].OnHold != c.order {
			t.Errorf("%s: orders %+v, %v; want one on hold for %q", c.name, orders, err, c.order)
		}
		var rows []string
		for _, m := range mgr.readOpenTrades(stub).matches {
			rows = append(rows, m.OnHold)
		}
		if !slices.Equal(rows, c.rows) {
			t.Errorf("%s: rows on hold for %q, want %q", c.name, rows, c.rows)
		}
	}
}
