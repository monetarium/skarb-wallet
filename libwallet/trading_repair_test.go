//go:build !android && !ios

package libwallet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/order"
	"github.com/asdine/storm"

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

// noDB: no wallet.db is there, so that a failed repair counts as having moved it.
func noDB() os.FileInfo { return nil }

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
	lockedRead := &core.WalletState{Running: true, Balance: &core.WalletBalance{Balance: &db.Balance{Stamp: time.Now().Add(time.Hour)}}}
	balanceRead := walletAt(5, 0, false)
	balanceRead.Balance = &core.WalletBalance{Balance: &db.Balance{Stamp: time.Now().Add(time.Hour)}}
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
		{name: "opens, its balance unread", core: repairCoreStub{st: closed, opened: walletAt(5, 0, false), openErr: damaged}, repaired: true, calls: []string{openCall, recoverCall}},
		{name: "opens, its balance unread, an order booked", core: repairCoreStub{st: closed, opened: walletAt(5, 0, false), openErr: damaged, orders: booked(btc.BipID, order.OrderStatusBooked)}, err: ErrTradingRepairOrders, calls: []string{openCall}},
		{name: "opens, core's database not written", core: repairCoreStub{st: closed, opened: balanceRead, openErr: damaged}, calls: []string{openCall}},
		{name: "locked", core: repairCoreStub{st: locked, opened: walletAt(5, 0, false)}, calls: []string{openCall}},
		{name: "locked, and stays so", core: repairCoreStub{st: locked, openErr: damaged}, repaired: true, calls: []string{openCall, recoverCall}},
		{name: "locked, its balance read", core: repairCoreStub{st: locked, opened: lockedRead, openErr: damaged}, repaired: true, calls: []string{openCall, recoverCall}},
		{name: "core stops at the open", core: repairCoreStub{st: closed, openErr: ErrTradingNotRunning}, err: ErrTradingNotRunning, calls: []string{openCall}},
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
		{name: "stuck, the computer offline", core: repairCoreStub{st: walletAt(5, 0, false)}, stuck: true},
		{name: "stuck, an order from the coin as base booked", core: repairCoreStub{st: walletAt(5, 3, false), orders: []*core.Order{{BaseID: btc.BipID, QuoteID: ltc.BipID, Status: order.OrderStatusBooked}}}, stuck: true, err: ErrTradingRepairOrders},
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
		repaired, err := r.run(&c.core, btc.BipID, []byte("pw"), c.free, noDB, func() {})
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
	want("stuck, with one peer", walletAt(5, 1, false), RepairStuck)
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
	if repaired, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
		t.Fatal(repaired, err)
	}
	if got := r.repaired[btc.BipID]; !slices.Equal(got, []string{id(1).String(), id(6).String()}) {
		t.Errorf("matches noted: %v", got)
	}
	want("scanning", walletAt(1, 0, false), RepairScanning)
	market := &TradingMarket{Base: "VAR", Quote: "BTC", BaseID: mon.BipID, QuoteID: btc.BipID}
	uses := func(when string, state WalletReadiness, spend error) {
		t.Helper()
		if got := r.settling(stub, market); state == WalletSyncing && got.Percent != -1 || got.State != state || got.Coin != map[bool]string{true: "BTC"}[state != WalletReady] {
			t.Errorf("%s: an order waits for %+v, want %d", when, got, state)
		}
		if err := r.spendable(stub, btc.BipID); !errors.Is(err, spend) {
			t.Errorf("%s: a send %v, want %v", when, err, spend)
		}
		if err := r.spendable(stub, ltc.BipID); err != nil {
			t.Errorf("%s: a send of the other coin: %v", when, err)
		}
	}
	uses("scanning", WalletSyncing, ErrTradingSwapUnsent)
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
	uses("synced, two swaps not sent", WalletSwapUnsent, ErrTradingSwapUnsent)
	stub.ordersErr = errors.New("database")
	if err := r.spendable(stub, btc.BipID); !errors.Is(err, stub.ordersErr) {
		t.Errorf("a send with the orders unread: %v", err)
	}
	want("synced, the orders unread", walletAt(9, 3, true), RepairNone)
	stub.ordersErr = nil
	want("synced, the orders read again", walletAt(9, 3, true), RepairRestart)
	bonds := &BondStatus{Choices: []BondChoice{{Symbol: "VAR", Amount: 5}, {Symbol: "BTC", Amount: 5}}}
	for coin, refused := range map[string]error{"BTC": ErrTradingSwapUnsent, "VAR": nil} {
		if _, err := r.bondChoice(stub, bonds, coin, 5); !errors.Is(err, refused) {
			t.Errorf("a renewal in %s with a swap not sent: %v, want %v", coin, err, refused)
		}
	}
	if _, err := r.bondChoice(stub, bonds, "VAR", 6); !errors.Is(err, ErrTradingBondAmount) {
		t.Errorf("a bond at another amount than the user saw: %v", err)
	}
	stub.orders = append(stub.orders, &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Matches: []*core.Match{{MatchID: id(9), Active: true}}})
	r.look(btc.BipID, walletAt(9, 0, false), true)
	r.noteUnsent(stub, btc.BipID, walletAt(9, 0, false))
	want("its peers lost after the scan", walletAt(9, 0, false), RepairRestart)
	if got := r.repaired[btc.BipID]; slices.Contains(got, id(9).String()) {
		t.Errorf("a match made after the scan is noted: %v", got)
	}
	stub.orders = stub.orders[:2]
	ord.Matches[0].Revoked = true
	want("synced, one swap not sent", walletAt(9, 3, true), RepairRestart)
	ord.Matches[5].Swap = sent
	stub.orders = append(stub.orders, &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Matches: []*core.Match{{MatchID: id(9), Active: true}}})
	want("synced, none waits but one made since", walletAt(9, 3, true), RepairNone)
	stub.orders = stub.orders[:2]
	uses("synced, none waits", WalletReady, nil)
	ord.Matches[5].Swap = nil
	want("over", walletAt(9, 3, true), RepairNone)
}

// TestRepairAgainWhenStuck: a repair of a stuck wallet that failed is offered
// again at once, the wallet back where it was or lower.
func TestRepairAgainWhenStuck(t *testing.T) {
	var r repairState
	stuckAt(&r, 5)
	stub := &repairCoreStub{st: walletAt(5, 3, false), recovered: walletAt(2, 3, false), recover: func() error { return errors.New("disk") }}
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); err == nil {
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
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); err == nil {
		t.Fatal("no error")
	}
	if got := r.state(stub, btc.BipID); got != RepairNotOpened {
		t.Errorf("locked: %v", got)
	}
	stub.openErr, stub.opened = nil, walletAt(1, 3, false)
	if repaired, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
		t.Error(repaired, err)
	}
	if got := r.state(stub, btc.BipID); got != RepairScanning {
		t.Errorf("opened: %v", got)
	}
	stuckAt(&r, 1)
	if got := r.state(stub, btc.BipID); got != RepairScanStuck {
		t.Errorf("opened, its scan stuck: %v", got)
	}

	// The same for a wallet that was open and stuck: the new one, at the same
	// height, has stood still for no look yet.
	var stuck repairState
	stuckAt(&stuck, 5)
	locked := walletAt(5, 3, false)
	locked.Open = false
	stub = &repairCoreStub{st: walletAt(5, 3, false), recovered: locked, recover: func() error { return errors.New("unlock") }}
	if _, err := stuck.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); err == nil {
		t.Fatal("no error")
	}
	stub.opened = walletAt(5, 3, false)
	if repaired, err := stuck.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
		t.Error(repaired, err)
	}
	if got := stuck.state(stub, btc.BipID); got != RepairScanning {
		t.Errorf("stuck before, opened: %v", got)
	}
}

// TestRepairConnectFailed: a repair that fails with the new files made, but not
// connected: the next try opens them, and is told as the repair, with its scan
// and the swap not sent. With the wallet stuck before, core connects it again on
// the new files: it is offered again until it moves.
func TestRepairConnectFailed(t *testing.T) {
	unsent := []*core.Order{{BaseID: mon.BipID, QuoteID: btc.BipID, Status: order.OrderStatusExecuted,
		Matches: []*core.Match{{MatchID: dex.Bytes{1}, Active: true}}}}
	synced := func(r *repairState) {
		for range syncedLooks {
			r.look(btc.BipID, walletAt(9, 3, true), true)
		}
	}
	var r repairState
	stub := &repairCoreStub{st: &core.WalletState{}, orders: unsent, openErr: errors.New("damaged"), recover: func() error { return errors.New("disk full") }}
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); err == nil {
		t.Fatal("no error")
	}
	if got := r.state(stub, btc.BipID); got != RepairNotOpened {
		t.Errorf("after the failure: %v", got)
	}
	stub.openErr, stub.opened = nil, walletAt(1, 3, false)
	if repaired, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
		t.Errorf("the next try: %v, %v", repaired, err)
	}
	if got := r.state(stub, btc.BipID); got != RepairScanning {
		t.Errorf("the new files open: %v", got)
	}
	stuckAt(&r, 1)
	if got := r.state(stub, btc.BipID); got != RepairStuck {
		t.Errorf("the new files stuck, no repair of theirs done: %v", got)
	}
	again := &repairCoreStub{st: walletAt(1, 3, false)}
	if repaired, err := r.run(again, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
		t.Errorf("a repair of the stuck new files: %v, %v", repaired, err)
	}
	stuckAt(&r, 1)
	if got := r.state(again, btc.BipID); got != RepairScanStuck {
		t.Errorf("repaired after a failure, and stuck: %v", got)
	}
	r.mu.Lock()
	r.repaired[btc.BipID] = []string{dex.Bytes{1}.String()}
	r.mu.Unlock()
	synced(&r)
	stub.st = walletAt(9, 3, true)
	if got := r.state(stub, btc.BipID); got != RepairRestart {
		t.Errorf("synced, a swap not sent: %v", got)
	}

	r = repairState{}
	stuckAt(&r, 5)
	stub = &repairCoreStub{st: walletAt(5, 3, false), orders: unsent, recovered: walletAt(1, 3, false), recover: func() error { return errors.New("disk full") }}
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); err == nil {
		t.Fatal("no error")
	}
	if got := r.state(stub, btc.BipID); got != RepairStuck {
		t.Errorf("stuck before, after the failure: %v", got)
	}
	stub.st = walletAt(2, 3, false)
	r.look(btc.BipID, stub.st, true)
	if got := r.state(stub, btc.BipID); got != RepairScanning {
		t.Errorf("it moves: %v", got)
	}
	synced(&r)
	stub.st = walletAt(9, 3, true)
	if got := r.state(stub, btc.BipID); got != RepairRestart {
		t.Errorf("synced, a swap not sent: %v", got)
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
	looks(1, &core.WalletState{SyncStatus: &asset.SyncStatus{Blocks: 9}}) // core keeps a closed wallet's last one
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

// TestSyncedLooks: a repaired wallet's balance is complete after three synced
// looks in a row, those before the repair not counted.
func TestSyncedLooks(t *testing.T) {
	var r repairState
	look := func(synced ...bool) {
		for _, s := range synced {
			r.look(btc.BipID, walletAt(9, 3, s), true)
		}
	}
	look(true, true, true)
	r.setRepaired(btc.BipID, nil)
	for _, c := range []struct {
		looks []bool
		scans bool
	}{{nil, true}, {[]bool{true, true}, true}, {[]bool{false}, true}, {[]bool{true, true}, true}, {[]bool{true}, false}} {
		if look(c.looks...); r.scans(btc.BipID) != c.scans {
			t.Errorf("after %v: scans %v", c.looks, !c.scans)
		}
	}
}

// TestRepairFigures: the texts and the PR name these.
func TestRepairFigures(t *testing.T) {
	if stuckLooks*stuckTick != 30*time.Minute || repairSpace != 1_500_000_000 || scanSpace != 1_000_000_000 {
		t.Error(stuckLooks*stuckTick, repairSpace, scanSpace)
	}
}

// TestWatch: the looks find a wallet that stands still, count none of them
// offline, and note a match made while a repaired one syncs.
func TestWatch(t *testing.T) {
	watch := func(r *repairState, stub *repairCoreStub, ok func() bool) bool {
		done, over := make(chan struct{}), make(chan struct{})
		go func() { r.watch(stub, done, time.Millisecond); close(over) }()
		defer func() { close(done); <-over }()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if ok() {
				return true
			}
		}
		return false
	}
	var r repairState
	stub := &repairCoreStub{st: walletAt(5, 3, false)}
	if !watch(&r, stub, func() bool { return r.state(stub, btc.BipID) == RepairStuck }) {
		t.Error("a wallet that stands still is not found stuck")
	}

	var offline repairState
	stub = &repairCoreStub{st: walletAt(5, 0, false)}
	begun := time.Now()
	watch(&offline, stub, func() bool { return time.Since(begun) > 200*time.Millisecond })
	if l, seen := offline.looks[btc.BipID]; !seen || l.n != 0 {
		t.Errorf("offline: %+v, looked at %v; want no look counted", l, seen)
	}

	var repaired repairState
	repaired.setRepaired(btc.BipID, nil)
	stub = &repairCoreStub{st: walletAt(5, 3, false), orders: []*core.Order{{BaseID: mon.BipID, QuoteID: btc.BipID, Matches: []*core.Match{{MatchID: dex.Bytes{1}, Active: true}}}}}
	if !watch(&repaired, stub, func() bool { return errors.Is(repaired.spendable(stub, btc.BipID), ErrTradingSwapUnsent) }) {
		t.Error("a match made during the scan is not noted")
	}

	// Synced already, though not for long enough: core has the match's coins.
	var synced repairState
	synced.setRepaired(btc.BipID, nil)
	synced.look(btc.BipID, walletAt(9, 3, true), true)
	if synced.noteUnsent(stub, btc.BipID, walletAt(9, 3, true)); len(synced.repaired[btc.BipID]) != 0 {
		t.Error("a match made once synced is noted")
	}

	// Core stops while its orders are read: nothing is noted, and nothing panics.
	var stopped repairState
	stopped.setRepaired(btc.BipID, nil)
	defer func() {
		if p := recover(); p != nil || stopped.isRepaired(btc.BipID) {
			t.Errorf("core stopped during the read: panic %v, counts as repaired %v", p, stopped.isRepaired(btc.BipID))
		}
	}()
	stopped.noteUnsent(clearsOnRead{stub, &stopped}, btc.BipID, walletAt(5, 3, false))
}

// clearsOnRead is core that stops while its orders are read.
type clearsOnRead struct {
	*repairCoreStub
	r *repairState
}

func (c clearsOnRead) ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error) {
	c.r.clear()
	return c.repairCoreStub.ActiveOrders()
}

// TestRepairBesideScan: a repair beside the other coin's scan needs the space of both.
func TestRepairBesideScan(t *testing.T) {
	var r repairState
	r.setRepaired(ltc.BipID, nil)
	stub := &repairCoreStub{st: &core.WalletState{}, openErr: errors.New("damaged")}
	if _, err := r.run(stub, btc.BipID, []byte("pw"), func() (uint64, error) { return repairSpace, nil }, noDB, func() {}); !errors.Is(err, ErrTradingRepairSpace) {
		t.Errorf("%v, calls %q", err, stub.calls)
	}
}

// TestSettlingWallets: VAR's wallet locked, as after a send, keeps no order
// back; the coin a repair left broken does as the base too.
func TestSettlingWallets(t *testing.T) {
	var r repairState
	state := stateStub(func(id uint32) *core.WalletState {
		return &core.WalletState{Running: true, Open: id != mon.BipID}
	})
	if got := r.settling(state, &TradingMarket{BaseID: mon.BipID, QuoteID: btc.BipID}); got != (WalletWait{}) {
		t.Errorf("VAR locked: %+v", got)
	}
	r.setRepaired(btc.BipID, nil)
	if got := r.settling(state, &TradingMarket{BaseID: btc.BipID, QuoteID: ltc.BipID}); got.Coin != "BTC" || got.State != WalletSyncing {
		t.Errorf("the base coin's scan: %+v", got)
	}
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
	mgr.dex.core = new(core.Core) // a reset's, kept and not logged in
	if _, err := mgr.RepairTradingWallet("BTC", "pw"); !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("with a reset's core: %v", err)
	}
	mgr.dex.core = nil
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
		return onHold(btcOrder, nil, mgr.openedWallets(stub)) + onHold(ltcOrder, nil, mgr.openedWallets(stub))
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

// waitCore is core for a turn-on's discovery and a repair of the BTC wallet; the
// other wallets are synced.
type waitCore struct {
	finder
	btc        atomic.Pointer[core.WalletState]
	recover    func()
	discovered chan struct{}
	atDiscover func()
}

func (c *waitCore) WalletState(id uint32) *core.WalletState {
	if id == btc.BipID {
		return c.btc.Load()
	}
	return walletAt(9, 3, true)
}

func (c *waitCore) DiscoverAccount(host string, pw []byte, cert any) (*core.Exchange, bool, error) {
	c.atDiscover()
	close(c.discovered)
	return c.finder.DiscoverAccount(host, pw, cert)
}

func (c *waitCore) OpenWallet(uint32, []byte) error { return errors.New("damaged") }

func (c *waitCore) RecoverWallet(uint32, []byte, bool) error {
	c.btc.Store(nil)
	c.recover()
	c.btc.Store(walletAt(1, 3, false))
	return nil
}

func (c *waitCore) ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error) {
	return nil, nil, nil
}

// waitingTurnOn is a manager whose turn-on waits for a stuck BTC wallet, and the
// unlock of a repair started beside it.
func waitingTurnOn(t *testing.T, progress func(TradingProgress)) (mgr *AssetsManager, c *waitCore, unlock func()) {
	t.Helper()
	db, err := storm.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	mgr = &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation, DB: db}}
	mgr.dex.done = make(chan struct{})
	stuckAt(&mgr.dex.repair, 5)
	c = &waitCore{discovered: make(chan struct{}), atDiscover: func() {}}
	c.btc.Store(walletAt(5, 3, false))
	over := make(chan struct{})
	mgr.dex.turnOn.Lock()
	if _, ok := mgr.lockRepair(); ok {
		t.Error("a repair started beside a turn-on before its wait")
	}
	go func() {
		defer close(over)
		defer mgr.dex.turnOn.Unlock()
		_ = mgr.discover(c, nil, progress)
	}()
	t.Cleanup(func() {
		<-over
		db.Close()
	})
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if unlock, ok := mgr.lockRepair(); ok {
			return mgr, c, unlock
		}
		if time.Now().After(end) {
			close(mgr.dex.done)
			t.Fatal("no repair starts beside a turn-on that waits for the syncs")
		}
	}
}

// TestRepairBesideWait: with a turn-on waiting for a stuck wallet, that wallet
// is repaired; the account's discovery starts only after the repair and the new
// wallet's sync, though core has no such wallet meanwhile and the others are
// synced. A second repair is refused during the first, and one during the
// discovery.
func TestRepairBesideWait(t *testing.T) {
	var shown atomic.Pointer[[]WalletSync]
	mgr, c, unlock := waitingTurnOn(t, func(p TradingProgress) { shown.Store(&p.Syncs) })
	c.atDiscover = func() {
		if _, ok := mgr.lockRepair(); ok {
			t.Error("a repair started beside the discovery")
		}
	}
	notYet := func(when string) {
		select {
		case <-c.discovered:
			t.Errorf("%s: the discovery started", when)
		case <-time.After(2500 * time.Millisecond): // two polls of the wait
		}
	}
	c.recover = func() {
		if _, ok := mgr.lockRepair(); ok {
			t.Error("a second repair started beside the first")
		}
		notYet("during the repair")
		if got := *shown.Load(); !slices.Contains(got, WalletSync{Symbol: "BTC"}) {
			t.Errorf("the wallet under repair is told as %+v, want not synced", got)
		}
	}
	if repaired, err := mgr.dex.repair.run(c, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
		t.Errorf("the repair: %v, %v", repaired, err)
	}
	unlock()
	notYet("during the scan")
	again, ok := mgr.lockRepair()
	if !ok {
		t.Fatal("no second repair after the first, the wait still on")
	}
	again()
	c.btc.Store(walletAt(9, 3, true))
	select {
	case <-c.discovered:
	case <-time.After(10 * time.Second):
		close(mgr.dex.done)
		t.Fatal("no discovery with every wallet synced")
	}
}

// TestRepairBesideWaitShutdown: core stopped during a repair beside a turn-on's
// wait, a shutdown goes on, to close the databases, only once the repair
// returned. No repair starts after that, and no discovery.
func TestRepairBesideWaitShutdown(t *testing.T) {
	mgr, c, unlock := waitingTurnOn(t, nil)
	close(mgr.dex.done)
	over := make(chan struct{})
	go func() {
		mgr.waitTurnOn()
		close(over)
	}()
	select {
	case <-over:
		t.Error("the shutdown went on beside a repair")
	case <-time.After(2 * time.Second): // past the wait's next poll
	}
	unlock()
	select {
	case <-over:
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown still waits after the repair")
	}
	if _, ok := mgr.dex.repair.startBeside(); ok {
		t.Error("a repair started after the wait")
	}
	if c.tries != 0 {
		t.Error("a discovery on a stopped core")
	}
}

// TestRepairAsWaitEnds: a repair that begins and returns while the wait reads the
// states makes it read them again; one asked for in the instant the wait ends
// either keeps it from ending or is refused.
func TestRepairAsWaitEnds(t *testing.T) {
	var r repairState
	reads := 0
	quit := make(chan struct{})
	state := func(id uint32) *core.WalletState {
		if id == btc.BipID {
			if reads++; reads == 2 {
				return walletAt(1, 3, false) // the new wallet
			}
		}
		if id == ltc.BipID && reads == 1 { // BTC's old state is read
			end, ok := r.startBeside()
			if !ok {
				t.Error("no repair during the wait")
				return nil
			}
			end()
		}
		return walletAt(9, 3, true)
	}
	if err := r.waitSyncs(state, nil, quit, time.Millisecond); err != nil || reads != 3 {
		t.Errorf("a repair within a poll: %v, %d reads, want 3", err, reads)
	}

	synced := func(uint32) *core.WalletState { return walletAt(9, 3, true) }
	for range 500 {
		var r repairState
		var over atomic.Bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = r.waitSyncs(synced, nil, quit, time.Microsecond)
			over.Store(true)
		}()
		for !over.Load() {
			if end, ok := r.startBeside(); ok {
				time.Sleep(10 * time.Microsecond)
				if over.Load() {
					t.Fatal("the wait ended beside a repair")
				}
				end()
				break
			}
		}
		<-done
		if _, ok := r.startBeside(); ok {
			t.Fatal("a repair started after the wait")
		}
	}
}

// TestOpenHeld: a repair's open of a wallet waits for a change under way, as a
// shutdown waits for it, and is refused once core is gone.
func TestOpenHeld(t *testing.T) {
	mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
	mgr.passChange.Lock()
	done := make(chan error, 1)
	go func() { done <- openHeld{new(core.Core), mgr}.OpenWallet(btc.BipID, nil) }()
	select {
	case err := <-done:
		t.Fatalf("the open did not wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	mgr.passChange.Unlock()
	if err := <-done; !errors.Is(err, ErrTradingNotRunning) {
		t.Errorf("with core gone: %v", err)
	}
}

// TestOpenBroken: a start goes on without a BTC or LTC wallet that connects and
// then does not unlock or give its balance, and offers its repair, which makes it
// again; VAR's failure still ends the start.
func TestOpenBroken(t *testing.T) {
	damaged := errors.New("damaged")
	market := &TradingMarket{Base: "VAR", Quote: "BTC", BaseID: mon.BipID, QuoteID: btc.BipID}
	for name, st := range map[string]*core.WalletState{"locked": {Running: true}, "its balance unread": walletAt(5, 3, true)} {
		mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
		r := &mgr.dex.repair
		stub := &repairCoreStub{st: st, openErr: damaged}
		if err := mgr.openDEXWallets(varOpens{stub}, []byte("pw")); err != nil {
			t.Fatalf("%s: the start fails: %v", name, err)
		}
		if got := r.state(stub, btc.BipID); got != RepairNotOpened {
			t.Errorf("%s: %v", name, got)
		}
		if got := r.settling(stub, market); got.State != WalletNotOpened || got.Coin != "BTC" {
			t.Errorf("%s: an order waits for %+v", name, got)
		}
		// Opened by a click, it is no longer broken.
		sound := &repairCoreStub{st: st, opened: walletAt(5, 3, true)}
		if repaired, err := r.run(sound, btc.BipID, []byte("pw"), plenty, noDB, func() {}); repaired || err != nil || r.state(sound, btc.BipID) != RepairNone {
			t.Errorf("%s: opened by a click: %v, %v, state %v", name, repaired, err, r.state(sound, btc.BipID))
		}
		if err := mgr.openDEXWallets(varOpens{stub}, []byte("pw")); err != nil {
			t.Fatal(err)
		}
		// Opened by a later login, it is no longer broken.
		if err := mgr.openDEXWallets(&repairCoreStub{st: walletAt(5, 3, true)}, []byte("pw")); err != nil || r.isBroken(btc.BipID) {
			t.Errorf("%s: opened later: broken %v, %v", name, r.isBroken(btc.BipID), err)
		}
		if err := mgr.openDEXWallets(varOpens{stub}, []byte("pw")); err != nil {
			t.Fatal(err)
		}
		stub.recovered = walletAt(1, 3, false)
		if repaired, err := r.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {}); !repaired || err != nil {
			t.Errorf("%s: the repair %v, %v", name, repaired, err)
		}
		if got := r.state(stub, btc.BipID); got != RepairScanning {
			t.Errorf("%s, repaired: %v", name, got)
		}
	}
	mgr := &AssetsManager{params: &sharedW.InitParams{NetType: utils.Simulation}}
	if err := mgr.openDEXWallets(&repairCoreStub{st: walletAt(5, 3, true), openErr: damaged}, nil); !errors.Is(err, damaged) {
		t.Errorf("VAR does not open: %v", err)
	}
}

// TestWalletDB: a wallet.db moved away and made again is another file; with none
// there, a repair counts as having moved it.
func TestWalletDB(t *testing.T) {
	folder := t.TempDir()
	if fi := walletDB(folder); fi != nil || os.SameFile(fi, walletDB(folder)) {
		t.Errorf("no file: %v", fi)
	}
	file := filepath.Join(folder, "simnet", "wallet.db")
	if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func() {
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	old := walletDB(folder)
	if !os.SameFile(old, walletDB(folder)) {
		t.Error("the same file reads as another")
	}
	if err := os.Rename(file, filepath.Join(folder, "backup")); err != nil {
		t.Fatal(err)
	}
	if os.SameFile(old, walletDB(folder)) {
		t.Error("a file moved away reads as still there")
	}
	write()
	if os.SameFile(old, walletDB(folder)) {
		t.Error("a file made again reads as the old one")
	}
}

// TestRepairNothingMoved: a repair that fails with the old wallet.db in place, as
// after a wrong password, leaves the state as it was: the wallet is not told as
// repaired once it opens, and its coins are not held back. With another
// wallet.db there it is.
func TestRepairNothingMoved(t *testing.T) {
	damaged := errors.New("damaged")
	stat := func(name string) os.FileInfo {
		file := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	old, made := stat("old"), stat("new")
	unsent := []*core.Order{{BaseID: mon.BipID, QuoteID: btc.BipID, Status: order.OrderStatusExecuted,
		Matches: []*core.Match{{MatchID: dex.Bytes{1}, Active: true}}}}
	for _, c := range []struct {
		name   string
		st     *core.WalletState
		broken bool
		want   WalletRepair
	}{
		{"closed", &core.WalletState{Open: true}, false, RepairNotOpened},
		{"locked", &core.WalletState{Running: true}, false, RepairNotOpened},
		{"broken", walletAt(5, 3, true), true, RepairNotOpened},
		{"stuck", walletAt(5, 3, false), false, RepairStuck},
	} {
		for _, moved := range []bool{false, true} {
			var r repairState
			r.setBroken(btc.BipID, c.broken)
			if c.want == RepairStuck {
				stuckAt(&r, 5)
			}
			file := old
			stub := &repairCoreStub{st: c.st, openErr: damaged, orders: unsent, recover: func() error {
				if moved {
					file = made
				}
				return damaged
			}}
			db := func() os.FileInfo { return file }
			if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty, db, func() {}); !errors.Is(err, damaged) {
				t.Errorf("%s: %v", c.name, err)
			}
			if got := r.state(stub, btc.BipID); got != c.want {
				t.Errorf("%s, moved %v: state %v, want %v", c.name, moved, got, c.want)
			}
			if err := r.spendable(stub, btc.BipID); r.isRepaired(btc.BipID) != moved || errors.Is(err, ErrTradingSwapUnsent) != moved {
				t.Errorf("%s, moved %v: counts as repaired %v, a send %v", c.name, moved, r.isRepaired(btc.BipID), err)
			}
		}
	}
}

// TestRepairFailedAfterSync: a wallet repaired and synced stands still again, and
// the next repair fails with its files in place: it does not count as syncing
// since its repair once more, which would hold back orders in the coin.
func TestRepairFailedAfterSync(t *testing.T) {
	var r repairState
	r.setRepaired(btc.BipID, nil)
	for range syncedLooks {
		r.look(btc.BipID, walletAt(9, 3, true), true)
	}
	stuckAt(&r, 9)
	file, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stub := &repairCoreStub{st: walletAt(9, 3, false), recover: func() error { return asset.ErrWalletInUse }}
	before := r.state(stub, btc.BipID)
	if _, err := r.run(stub, btc.BipID, []byte("pw"), plenty, func() os.FileInfo { return file }, func() {}); !errors.Is(err, ErrTradingWalletInUse) {
		t.Fatal(err)
	}
	if got := r.state(stub, btc.BipID); got != before || got != RepairScanStuck {
		t.Errorf("after the failed repair: %v, before it %v", got, before)
	}
	r.look(btc.BipID, walletAt(10, 3, false), true)
	if got := r.state(&repairCoreStub{st: walletAt(10, 3, false)}, btc.BipID); got != RepairNone {
		t.Errorf("it moves again: %v", got)
	}
}

// TestRepairOpenStopped: core that stops during the open says nothing about the
// wallet, which was open before.
func TestRepairOpenStopped(t *testing.T) {
	var r repairState
	stub := &repairCoreStub{st: walletAt(5, 3, true), openErr: ErrTradingNotRunning}
	if err := r.open(stub, btc.BipID, []byte("pw")); !errors.Is(err, ErrTradingNotRunning) {
		t.Fatal(err)
	}
	if r.isBroken(btc.BipID) {
		t.Error("the wallet is marked as broken")
	}
}

// varOpens is a stub whose VAR wallet opens.
type varOpens struct{ *repairCoreStub }

func (s varOpens) OpenWallet(id uint32, pw []byte) error {
	if id == mon.BipID {
		return nil
	}
	return s.repairCoreStub.OpenWallet(id, pw)
}

// TestRepairHoldOff: core is busy right after a repair, so OpenTrades gives the
// read from before it, without the hold of the wallet that is open again. It
// stays after a repair that failed, and so does another coin's.
func TestRepairHoldOff(t *testing.T) {
	damaged := errors.New("damaged")
	for _, c := range []struct {
		name          string
		openErr, err  error
		repaired, off bool
	}{
		{"made again", damaged, nil, true, true},
		{"only opened", nil, nil, false, true},
		{"failed", damaged, damaged, false, false},
	} {
		var d dexState
		before := []ActiveMatch{{OnHold: "BTC", Repairable: true}, {OnHold: "LTC", Repairable: true}}
		d.open.Store(&openTrades{matches: before, orders: 2})
		stub := &repairCoreStub{st: &core.WalletState{}, openErr: c.openErr, recover: func() error { return c.err }}
		repaired, err := d.repair.run(stub, btc.BipID, []byte("pw"), plenty, noDB, func() {
			if !d.repair.isRunning(btc.BipID) {
				t.Errorf("%s: the repair counts as over with the hold still on", c.name)
			}
			d.holdOff("BTC")
		})
		if repaired != c.repaired || !errors.Is(err, c.err) {
			t.Fatalf("%s: %v, %v", c.name, repaired, err)
		}
		busy := make(chan struct{})
		got, orders := d.openTradesWithin(time.Millisecond, func() openTrades { <-busy; return openTrades{} })
		want := slices.Clone(before)
		if c.off {
			want[0] = ActiveMatch{}
		}
		if !slices.Equal(got, want) || orders != 2 {
			t.Errorf("%s: %+v and %d orders, want %+v and 2", c.name, got, orders, want)
		}
		if before[0].OnHold != "BTC" {
			t.Errorf("%s: a read given out before was changed", c.name)
		}
		close(busy)
	}
}

// TestUnsentSwapsSibling: a match with no swap yet, in an order whose swap before
// it is on record and not sent, needs no restart: core looks for that one's change.
func TestUnsentSwapsSibling(t *testing.T) {
	made := &core.Match{Active: true, Status: order.MakerSwapCast, Swap: &core.Coin{StringID: "s"}, MatchID: []byte{1}}
	next := &core.Match{Active: true, MatchID: []byte{2}}
	ord := &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Matches: []*core.Match{made, next}} // a buy pays in BTC
	apart := &core.Match{Active: true, MatchID: []byte{3}}
	orders := map[string][]*core.Order{"host": {ord}}
	if got := unsentSwaps(orders, btc.BipID); !slices.Equal(got, []string{next.MatchID.String()}) {
		t.Errorf("the swap before is sent: %v", got)
	}
	made.SwapUnsent = true
	if got := unsentSwaps(orders, btc.BipID); len(got) != 0 {
		t.Errorf("the swap before is not sent: %v", got)
	}
	orders["host"] = append(orders["host"], &core.Order{BaseID: mon.BipID, QuoteID: btc.BipID, Matches: []*core.Match{apart}})
	if got := unsentSwaps(orders, btc.BipID); !slices.Equal(got, []string{apart.MatchID.String()}) {
		t.Errorf("another order's: %v", got)
	}
	orders["host"] = orders["host"][:1]
	made.Active = false
	if got := unsentSwaps(orders, btc.BipID); !slices.Equal(got, []string{next.MatchID.String()}) {
		t.Errorf("the match before is over: %v", got)
	}
	made.Active = true
	// Core sets such a swap's coins aside at a tick, once the scan has found them.
	var r repairState
	stub := &repairCoreStub{st: walletAt(5, 3, false), orders: orders["host"]}
	spend := func(when string, id uint32, want error) {
		t.Helper()
		if err := r.spendable(stub, id); !errors.Is(err, want) {
			t.Errorf("%s: a send %v, want %v", when, err, want)
		}
	}
	spend("no repair", btc.BipID, nil)
	r.setRepaired(btc.BipID, nil)
	r.setRepaired(ltc.BipID, nil)
	spend("during the scan", btc.BipID, ErrTradingSwapUnsent)
	spend("the other coin", ltc.BipID, nil)
	ord.Matches = []*core.Match{{Active: true, Status: order.MakerSwapCast, Swap: made.Swap, MatchID: []byte{4}}, made}
	spend("not sent, after one that is", btc.BipID, ErrTradingSwapUnsent)
	ord.Matches = []*core.Match{made, next}
	made.Revoked = true
	spend("revoked", btc.BipID, nil)
	made.Revoked = false
	made.SwapUnsent = false
	spend("sent", btc.BipID, nil)
	made.SwapUnsent = true
	ord.Sell = true
	spend("a sell pays in VAR", btc.BipID, nil)
	ord.Sell = false
	stub.ordersErr = errors.New("database")
	spend("orders not read", btc.BipID, stub.ordersErr)
	stub.ordersErr = nil
	for range syncedLooks {
		r.look(btc.BipID, walletAt(9, 3, true), true)
	}
	spend("synced", btc.BipID, nil)
	if got := r.state(stub, btc.BipID); got != RepairNone { // core needs no restart for it
		t.Errorf("synced: state %v", got)
	}
}
