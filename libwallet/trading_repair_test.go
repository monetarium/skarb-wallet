//go:build !android && !ios

package libwallet

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// repairCoreStub is core for a repair of the BTC wallet: it lists the calls.
type repairCoreStub struct {
	st        *core.WalletState
	opened    *core.WalletState // the state OpenWallet leaves, if set
	openErr   error
	recovered *core.WalletState // as opened, for RecoverWallet
	recover   func() error
	orders    []*core.Order
	ordersErr error
	calls     []string
	varPeers  uint32
}

func (s *repairCoreStub) WalletState(id uint32) *core.WalletState {
	if id == mon.BipID {
		return &core.WalletState{Running: true, Open: true, PeerCount: s.varPeers}
	}
	return s.st
}

func (s *repairCoreStub) OpenWallet(id uint32, pw []byte) error {
	s.calls = append(s.calls, fmt.Sprintf("open %d %s", id, pw))
	if s.opened != nil {
		s.st = s.opened
	}
	return s.openErr
}

func (s *repairCoreStub) RecoverWallet(id uint32, pw []byte, force bool) error {
	s.calls = append(s.calls, fmt.Sprintf("recover %d %s %v", id, pw, force))
	if s.recovered != nil {
		s.st = s.recovered
	}
	if s.recover != nil {
		return s.recover()
	}
	return nil
}

func (s *repairCoreStub) ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error) {
	return map[string][]*core.Order{"host": s.orders}, nil, s.ordersErr
}

func walletAt(blocks uint64, peers uint32, synced bool) *core.WalletState {
	return &core.WalletState{Running: true, Open: true, PeerCount: peers, Synced: synced, SyncStatus: &asset.SyncStatus{Blocks: blocks, Synced: synced}}
}

func plenty() (uint64, error) { return repairSpace, nil }

// stuckAt makes r count the BTC wallet stuck at the height.
func stuckAt(r *repairState, blocks uint64) {
	for range stuckLooks + 1 {
		r.look(btc.BipID, walletAt(blocks, 3, false), true)
	}
}

const openCall, recoverCall = "open 0 pw", "recover 0 pw true"

// TestRepairRun: what a repair does in each state of the wallet. It opens a
// closed wallet first, and makes one again only when that failed for another
// reason than its files being held.
func TestRepairRun(t *testing.T) {
	closed, locked := &core.WalletState{Open: true}, &core.WalletState{Running: true}
	inUse := fmt.Errorf("OpenWallet: %w", asset.ErrWalletInUse)
	damaged := errors.New("wallet.db is damaged")
	booked := func(quote uint32, s order.OrderStatus) []*core.Order {
		return []*core.Order{{BaseID: mon.BipID, QuoteID: quote, Status: s}}
	}
	for _, c := range []struct {
		name     string
		core     repairCoreStub
		stuck    bool
		free     func() (uint64, error)
		repaired bool
		err      error
		calls    []string
	}{
		{name: "not loaded", err: ErrTradingWalletNotLoaded},
		{name: "opens now", core: repairCoreStub{st: closed, opened: walletAt(5, 0, false)}, calls: []string{openCall}},
		{name: "opens now, its balance unread", core: repairCoreStub{st: closed, opened: walletAt(5, 0, false), openErr: damaged}, calls: []string{openCall}},
		{name: "locked", core: repairCoreStub{st: locked, opened: walletAt(5, 0, false)}, calls: []string{openCall}},
		{name: "locked, and stays so", core: repairCoreStub{st: locked, openErr: damaged}, err: damaged, calls: []string{openCall}},
		{name: "files held", core: repairCoreStub{st: closed, openErr: inUse}, err: ErrTradingWalletInUse, calls: []string{openCall}},
		{name: "damaged", core: repairCoreStub{st: closed, openErr: damaged}, repaired: true, calls: []string{openCall, recoverCall}},
		{name: "damaged, an order booked", core: repairCoreStub{st: closed, openErr: damaged, orders: booked(btc.BipID, order.OrderStatusBooked)}, repaired: true, calls: []string{openCall, recoverCall}},
		{name: "damaged, files held since", core: repairCoreStub{st: closed, openErr: damaged, recover: func() error { return inUse }}, err: ErrTradingWalletInUse, calls: []string{openCall, recoverCall}},
		{name: "damaged, the repair fails", core: repairCoreStub{st: closed, openErr: damaged, recover: func() error { return damaged }}, err: damaged, calls: []string{openCall, recoverCall}},
		{name: "damaged, no space", core: repairCoreStub{st: closed, openErr: damaged}, free: func() (uint64, error) { return repairSpace - 1, nil }, err: ErrTradingRepairSpace, calls: []string{openCall}},
		{name: "damaged, space unread", core: repairCoreStub{st: closed, openErr: damaged}, free: func() (uint64, error) { return 0, errors.New("stat") }, repaired: true, calls: []string{openCall, recoverCall}},
		{name: "damaged, orders unread", core: repairCoreStub{st: closed, openErr: damaged, ordersErr: damaged}, err: damaged, calls: []string{openCall}},
		{name: "works", core: repairCoreStub{st: walletAt(5, 3, false)}},
		{name: "stuck", core: repairCoreStub{st: walletAt(5, 3, false)}, stuck: true, repaired: true, calls: []string{recoverCall}},
		{name: "stuck until now", core: repairCoreStub{st: walletAt(6, 3, false)}, stuck: true},
		{name: "stuck, an order booked", core: repairCoreStub{st: walletAt(5, 3, false), orders: booked(btc.BipID, order.OrderStatusBooked)}, stuck: true, err: ErrTradingRepairOrders},
		{name: "stuck, an order in its epoch", core: repairCoreStub{st: walletAt(5, 3, false), orders: booked(btc.BipID, order.OrderStatusEpoch)}, stuck: true, err: ErrTradingRepairOrders},
		{name: "stuck, another coin's order", core: repairCoreStub{st: walletAt(5, 3, false), orders: booked(ltc.BipID, order.OrderStatusBooked)}, stuck: true, repaired: true, calls: []string{recoverCall}},
		{name: "stuck, an executed order", core: repairCoreStub{st: walletAt(5, 3, false), orders: booked(btc.BipID, order.OrderStatusExecuted)}, stuck: true, repaired: true, calls: []string{recoverCall}},
	} {
		var r repairState
		if c.stuck {
			stuckAt(&r, 5)
		}
		if c.free == nil {
			c.free = plenty
		}
		repaired, err := r.run(&c.core, btc.BipID, []byte("pw"), c.free)
		if repaired != c.repaired || !errors.Is(err, c.err) || !slices.Equal(c.core.calls, c.calls) {
			t.Errorf("%s: repaired %v, %v, calls %q; want %v, %v, %q", c.name, repaired, err, c.core.calls, c.repaired, c.err, c.calls)
		}
		if r.isRunning(btc.BipID) {
			t.Errorf("%s: still marked as running", c.name)
		}
	}
}

// TestRepairState: what is offered or said, by the wallet's state.
func TestRepairState(t *testing.T) {
	var r repairState
	stub := &repairCoreStub{}
	want := func(when string, st *core.WalletState, w WalletRepair) {
		t.Helper()
		stub.st = st
		if got := r.state(stub, btc.BipID); got != w {
			t.Errorf("%s: %v, want %v", when, got, w)
		}
	}
	want("not loaded", nil, RepairNone)
	want("not running", &core.WalletState{Open: true}, RepairNotOpened)
	want("locked", &core.WalletState{Running: true}, RepairNotOpened)
	want("syncing", walletAt(5, 3, false), RepairNone)
	stuckAt(&r, 5)
	want("stuck", walletAt(5, 3, false), RepairStuck)
	want("stuck, the computer offline", walletAt(5, 0, false), RepairNone)
	stub.varPeers = 2
	want("stuck, with no peers of its own", walletAt(5, 0, false), RepairStuck)
	stub.varPeers = 0
	want("moved", walletAt(6, 3, false), RepairNone)
	want("synced", walletAt(5, 3, true), RepairNone)

	// A repair with two matches whose own swap is not sent, and others.
	id := func(b byte) dex.Bytes { return dex.Bytes{b} }
	sent := &core.Coin{}
	ord := &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Status: order.OrderStatusExecuted, Matches: []*core.Match{
		{MatchID: id(1), Active: true}, {MatchID: id(2), Active: true, Swap: sent}, {MatchID: id(3), Active: true, Revoked: true},
		{MatchID: id(4)}, {MatchID: id(5), Active: true, IsCancel: true}, {MatchID: id(6), Active: true},
	}}
	sells := &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Sell: true, Matches: []*core.Match{{MatchID: id(7), Active: true}}}
	stub.orders = []*core.Order{ord, sells}
	stub.recovered = walletAt(1, 0, false)
	stub.recover = func() error {
		want("during it", nil, RepairRunning)
		if got := r.state(stub, ltc.BipID); got != RepairNone {
			t.Errorf("the other coin during it: %v", got)
		}
		stub.st = stub.recovered
		return nil
	}
	stub.st = walletAt(5, 3, false)
	if repaired, err := r.run(stub, btc.BipID, []byte("pw"), plenty); !repaired || err != nil {
		t.Fatal(repaired, err)
	}
	if got := r.repaired[btc.BipID]; !slices.Equal(got, []string{id(1).String(), id(6).String()}) {
		t.Errorf("matches noted: %v", got)
	}
	want("scanning", walletAt(1, 0, false), RepairScanning)
	for range stuckLooks + 1 {
		r.look(btc.BipID, walletAt(1, 3, false), true)
	}
	want("scanning, no block for long", walletAt(1, 3, false), RepairScanStuck)
	stub.orders = append(stub.orders, &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Matches: []*core.Match{{MatchID: id(8), Active: true}}})
	r.noteUnsent(stub, btc.BipID, walletAt(1, 3, false))
	r.noteUnsent(stub, ltc.BipID, walletAt(1, 3, false))
	if got := r.repaired[btc.BipID]; len(got) != 3 || got[2] != id(8).String() || len(r.repaired) != 1 {
		t.Errorf("a match made during the scan: %v", r.repaired)
	}
	stub.orders = stub.orders[:2]
	for i := range syncedLooks {
		want(fmt.Sprintf("synced for %d looks", i), walletAt(9, 3, true), RepairScanning)
		r.look(btc.BipID, walletAt(9, 3, true), true)
	}
	want("synced, two swaps not sent", walletAt(9, 3, true), RepairRestart)
	ord.Matches[0].Revoked = true
	want("synced, one swap not sent", walletAt(9, 3, true), RepairRestart)
	ord.Matches[5].Swap = sent
	want("synced, none waits", walletAt(9, 3, true), RepairNone)
	ord.Matches[5].Swap = nil
	want("over", walletAt(9, 3, true), RepairNone)
}

// TestRepairAgainWhenStuck: a repair of a stuck wallet that failed is offered
// again at once, the wallet back where it was or lower.
func TestRepairAgainWhenStuck(t *testing.T) {
	var r repairState
	stuckAt(&r, 5)
	stub := &repairCoreStub{st: walletAt(5, 3, false), recovered: walletAt(2, 3, false), recover: func() error { return errors.New("disk") }}
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty); err == nil {
		t.Fatal("no error")
	}
	if got := r.state(stub, btc.BipID); got != RepairStuck {
		t.Errorf("after a failed repair: %v", got)
	}
}

// TestRepairUnlockFailed: with the new wallet in place and only locked, the next
// try opens it, and its scan is still told.
func TestRepairUnlockFailed(t *testing.T) {
	var r repairState
	stub := &repairCoreStub{st: &core.WalletState{}, openErr: errors.New("damaged"), recovered: &core.WalletState{Running: true},
		recover: func() error { return errors.New("unlock") }}
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty); err == nil {
		t.Fatal("no error")
	}
	if got := r.state(stub, btc.BipID); got != RepairNotOpened {
		t.Errorf("locked: %v", got)
	}
	stub.openErr, stub.opened = nil, walletAt(1, 3, false)
	if repaired, err := r.run(stub, btc.BipID, []byte("pw"), plenty); repaired || err != nil {
		t.Error(repaired, err)
	}
	if got := r.state(stub, btc.BipID); got != RepairScanning {
		t.Errorf("opened: %v", got)
	}
}

// TestSyncLooks: only looks with the computer online and no new block count,
// those offline in between change nothing, and a
// wallet is stuck until it moves.
func TestSyncLooks(t *testing.T) {
	var r repairState
	stuck := func(when string, blocks uint64, want bool) {
		t.Helper()
		if got := r.stuck(btc.BipID, walletAt(blocks, 0, false), true); got != want {
			t.Errorf("%s: stuck %v", when, got)
		}
	}
	looks := func(n int, st *core.WalletState) {
		for range n {
			r.look(btc.BipID, st, st == nil || st.PeerCount > 0 || !st.Running)
		}
	}
	looks(stuckLooks, walletAt(5, 3, false)) // the first one sets the height
	stuck("one look short", 5, false)
	looks(stuckLooks, walletAt(5, 0, false))
	stuck("no peers for long", 5, false)
	looks(1, &core.WalletState{})
	looks(1, nil)
	looks(1, walletAt(5, 3, false))
	stuck("long enough", 5, true)
	looks(1, walletAt(5, 0, false))
	stuck("peers gone since", 5, true)
	looks(1, walletAt(6, 3, false))
	stuck("moved", 6, false)
	looks(stuckLooks, walletAt(6, 3, true))
	stuck("synced", 6, false)
	looks(stuckLooks, walletAt(4, 3, false))
	stuck("a lower height counts from its first look", 4, false)
	looks(1, walletAt(4, 3, false))
	stuck("at the lower height", 4, true)
	looks(1, &core.WalletState{Running: true}) // no status yet
}

// stateStub is core with wallet states only.
type stateStub func(uint32) *core.WalletState

func (f stateStub) WalletState(id uint32) *core.WalletState { return f(id) }
func (stateStub) OpenWallet(uint32, []byte) error           { return errors.New("not expected") }
func (stateStub) RecoverWallet(uint32, []byte, bool) error  { return errors.New("not expected") }
func (stateStub) ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error) {
	return nil, nil, errors.New("not expected")
}

// TestRepairSpace: a repair beside the other coin's scan needs the space that
// one still takes.
func TestRepairSpace(t *testing.T) {
	var r repairState
	want := func(when string, id uint32, n uint64) {
		t.Helper()
		if got := r.spaceFor(id); got != n {
			t.Errorf("%s: %d, want %d", when, got, n)
		}
	}
	want("alone", btc.BipID, repairSpace)
	r.setRepaired(ltc.BipID, nil)
	want("LTC scans", btc.BipID, repairSpace+scanSpace)
	want("LTC scans, for itself", ltc.BipID, repairSpace)
	for range syncedLooks {
		r.look(ltc.BipID, walletAt(9, 3, true), true)
	}
	want("LTC synced, its swaps wait for a restart", btc.BipID, repairSpace)
}

// TestSyncWatch: the looks end with core.
func TestSyncWatch(t *testing.T) {
	var r repairState
	var mu sync.Mutex
	asked := map[uint32]int{}
	done := make(chan struct{})
	over := make(chan struct{})
	go func() {
		r.watch(stateStub(func(id uint32) *core.WalletState {
			mu.Lock()
			defer mu.Unlock()
			if asked[id]++; asked[id] == 3 && id == ltc.BipID {
				close(done)
			}
			return nil
		}), done, time.Millisecond)
		close(over)
	}()
	select {
	case <-over:
	case <-time.After(10 * time.Second):
		t.Fatal("the watch did not end with core")
	}
	if asked[btc.BipID] < 3 {
		t.Errorf("looks: %v", asked)
	}
}

// TestRepairLock: a repair is refused while a turn-on, a login or a reset
// holds the lock, and with no trading running; the lock is free after it.
func TestRepairLock(t *testing.T) {
	mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
	mgr.dex.turnOn.Lock()
	if _, err := mgr.RepairTradingWallet("BTC", "pw"); !errors.Is(err, ErrTradingTurningOn) {
		t.Errorf("with the lock held: %v", err)
	}
	mgr.dex.turnOn.Unlock()
	if _, err := mgr.RepairTradingWallet("BTC", "pw"); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("with no core: %v", err)
	}
	if _, err := mgr.RepairTradingWallet("BTC", ""); !errors.Is(err, ErrStartupPassphraseRequired) {
		t.Errorf("with no password: %v", err)
	}
	if !mgr.dex.turnOn.TryLock() {
		t.Error("the lock is still held")
	}
	if got := mgr.TradingWalletRepair("BTC"); got != RepairNone {
		t.Errorf("with no core: %v", got)
	}
}

// TestUnderRepair: while core has no wallet for the coin under repair, its page
// stays in the menu, the order form names the repair, and nothing is on hold.
func TestUnderRepair(t *testing.T) {
	mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
	mgr.dex.unloaded.Store(&[]string{})
	gone := func(uint32) *core.WalletState { return nil }
	if got := mgr.dex.repair.listed(gone)(btc.BipID); got != nil {
		t.Error("a coin with no wallet and no repair is listed")
	}
	mgr.dex.repair.setRunning(btc.BipID, true)
	if got := tradingCoins(mgr.dex.repair.listed(gone)); !slices.Equal(got, []string{"BTC"}) {
		t.Errorf("coins in the menu: %v", got)
	}
	btcOrder := &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID}
	ltcOrder := &core.Order{BaseID: mon.BipID, QuoteID: ltc.BipID}
	stub := &orderCoreStub{states: map[uint32]*core.WalletState{
		mon.BipID: {Running: true, Open: true}, btc.BipID: nil, ltc.BipID: {}}}
	held := func() string {
		return onHold(btcOrder, mgr.openedWallets(stub)) + onHold(ltcOrder, mgr.openedWallets(stub))
	}
	if got := held(); got != "LTC" {
		t.Errorf("on hold during BTC's repair: %q, want the other coin alone", got)
	}
	wait := WalletWait{Coin: "BTC", State: WalletNotLoaded}
	if got := mgr.dex.repair.waitFor(wait); got.State != WalletRepairing || got.Coin != "BTC" {
		t.Errorf("the order form waits for %+v", got)
	}
	if got := mgr.dex.repair.waitFor(WalletWait{Coin: "LTC", State: WalletNotOpened}); got.State != WalletNotOpened {
		t.Errorf("the other coin: %+v", got)
	}
	if got := mgr.dex.repair.waitFor(WalletWait{}); got != (WalletWait{}) {
		t.Errorf("nothing to wait for: %+v", got)
	}
	mgr.dex.repair.setRunning(btc.BipID, false)
	if got := held(); got != "BTCLTC" {
		t.Errorf("on hold after it: %q", got)
	}
}

// TestClosedWalletBalance: no balance is asked of a wallet that is not running:
// core would open it, and hold the files a repair moves.
func TestClosedWalletBalance(t *testing.T) {
	_, err := coinWallet("BTC", &core.WalletState{Open: true}, func() (*core.WalletBalance, error) {
		t.Error("the balance was read")
		return nil, nil
	})
	if !errors.Is(err, ErrTradingWalletNotOpened) {
		t.Errorf("error %v", err)
	}
}
