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
func TestUnloadedWalletWithSwap(t *testing.T) { testUnloadedWallet(t, false) }

// TestUnloadedWalletWithSwapTurnOn: the same for a turn-on, with the wallets'
// folders gone, as core refuses to create a wallet over its files.
func TestUnloadedWalletWithSwapTurnOn(t *testing.T) { testUnloadedWallet(t, true) }

// TestUnloadedCoinAtStart: a start names the coin with the server out of reach
// too, and with trading stopped none is named.
func TestUnloadedCoinAtStart(t *testing.T) {
	mgr, _ := unloadedWallets(t, false)
	mgr.stopCore(false)
	if err := mgr.StartTrading(unloadedStartup, nil); err != nil {
		t.Fatal(err)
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

func testUnloadedWallet(t *testing.T, turnOn bool) {
	mgr, c := unloadedWallets(t, turnOn)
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
	if c.WalletState(ltc.BipID) == nil {
		t.Error("no new LTC wallet, with a finished order only")
	}
	if turnOn {
		return
	}
	if aside, _ := filepath.Glob(filepath.Join(assetdb, "btc-cut-*")); len(aside) != 0 {
		t.Errorf("the BTC wallet a swap needs was moved aside to %v", aside)
	}
	if aside, _ := filepath.Glob(filepath.Join(assetdb, "ltc-cut-*")); len(aside) != 1 {
		t.Errorf("the LTC wallet's old folder: moved aside to %v, want one", aside)
	}
}

// unloadedWallets is core started and logged in, its stored BTC and LTC wallets
// failing to load: BTC has a swap under way, LTC a finished order. noFolders
// removes the two wallets' folders first.
func unloadedWallets(t *testing.T, noFolders bool) (*AssetsManager, *core.Core) {
	t.Helper()
	const spend = "spending pass"
	noServer(t)
	appPW := []byte(unloadedStartup)
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", spend, sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)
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
	if _, err := c.InitializeClient(appPW, nil); err != nil {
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
	for id, status := range map[uint32]order.MatchStatus{btc.BipID: order.TakerSwapCast, ltc.BipID: order.MatchConfirmed} {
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
	for _, c := range []struct {
		name     string
		ready    bool
		base, qt *core.WalletState
		want     string
	}{
		{"running", true, open, off, ""},
		{"not ready, both open", false, open, open, ""},
		{"quote not running", false, open, off, "BTC"},
		{"quote back, but locked", false, open, locked, "BTC"},
		{"quote not loaded", false, open, nil, "BTC"},
		{"both", false, locked, off, "VAR"},
	} {
		o := &core.Order{ID: dex.Bytes{1}, BaseID: mon.BipID, QuoteID: btc.BipID, BaseSymbol: "var", QuoteSymbol: "btc", ReadyToTick: c.ready,
			Matches: []*core.Match{{Active: true}}}
		stub := &orderCoreStub{active: []*core.Order{{ID: dex.Bytes{2}, ReadyToTick: true}, o}, all: []*core.Order{o}, states: map[uint32]*core.WalletState{mon.BipID: c.base, btc.BipID: c.qt}}
		orders, err := openOrders(stub, dex.Simnet, "host")
		if err != nil {
			t.Fatal(err)
		}
		for _, got := range orders {
			want := ""
			if got.ID == o.ID.String() {
				want = c.want
			}
			if got.OnHold != want {
				t.Errorf("%s: order %s on hold for %q, want %q", c.name, got.ID, got.OnHold, want)
			}
		}
		rows := activeMatchRows(dex.Simnet, map[string][]*core.Order{"host": {o}}, time.Now(), stub.WalletState)
		if len(rows) != 1 || rows[0].OnHold != c.want {
			t.Errorf("%s: rows %+v, want one on hold for %q", c.name, rows, c.want)
		}
	}
}
