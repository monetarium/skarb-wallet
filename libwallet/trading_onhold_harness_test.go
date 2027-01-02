//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestSwapOnHold: Skarb, the taker, quits with its swap out, the maker
// redeems it, and Skarb starts with the file of core's BTC wallet gone. Core
// holds the match and redeems nothing. With the file back and a restart the
// redeem goes out.
func TestSwapOnHold(t *testing.T) { testSwapOnHold(t, false) }

// TestUnloadedStart: a start with the server in reach leaves the BTC wallet a
// swap needs where it is, and makes the LTC one again.
func TestUnloadedStart(t *testing.T) {
	mgr, _ := unloadedWallets(t, false, true, false)
	mgr.stopCore(false)
	if err := mgr.StartTrading(unloadedStartup, nil); err != nil {
		t.Fatal(err)
	}
	checkUnloaded(t, mgr)
	if aside, _ := filepath.Glob(filepath.Join(mgr.dexDir(), "assetdb", "btc-cut-*")); len(aside) != 0 {
		t.Errorf("the BTC wallet a swap needs was moved aside to %v", aside)
	}
}

// TestUnloadedTurnOn: the same for a turn-on on core's kept data, the wallets'
// folders gone.
func TestUnloadedTurnOn(t *testing.T) {
	mgr, _ := unloadedWallets(t, true, true, false)
	id := mgr.TradingWalletID()
	mgr.stopCore(false)
	if err := mgr.params.DB.Delete(appConfigBucketName, tradingWalletKey); err != nil {
		t.Fatal(err)
	}
	created, over := make(chan struct{}), make(chan error, 1)
	var once sync.Once
	go func() {
		over <- mgr.TurnOnTrading(id, "spending pass", unloadedStartup, func(p TradingProgress) {
			if p.Stage == TradingStageSync { // the wallets are made by now; VAR's never syncs here
				once.Do(func() { close(created) })
			}
		})
	}()
	select {
	case <-created:
		checkUnloaded(t, mgr)
	case err := <-over:
		t.Fatalf("the turn-on ended before the wallets' syncs: %v", err)
	case <-time.After(2 * time.Minute):
		t.Fatal("the turn-on did not reach the wallets' syncs")
	}
}

// startWithFileHeld starts Skarb while another program holds the BTC wallet's
// file, which core waits 20 s for at each try: the match is known to be on hold
// as soon as the start returns.
func startWithFileHeld(t *testing.T, h *tradingHarness, file string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close() // lets the file go
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(h.mgr.params.RootDir)
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(mgr)
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}
	if rows := activeMatches(mgr); len(rows) != 1 || rows[0].OnHold != "BTC" {
		t.Errorf("file held by another program, right after the start: rows %+v, want one on hold for BTC", rows)
	}
}

func checkUnloaded(t *testing.T, mgr *AssetsManager) {
	t.Helper()
	c := mgr.runningCore()
	if c == nil {
		t.Fatal("no DEX client")
	}
	if c.WalletState(btc.BipID) != nil {
		t.Error("a new BTC wallet over the one a swap needs")
	}
	if c.WalletState(ltc.BipID) == nil {
		t.Error("no new LTC wallet, with a finished order only")
	}
	if got := mgr.TradingUnloadedCoins(); !slices.Equal(got, []string{"BTC"}) {
		t.Errorf("coins named %v, want BTC", got)
	}
}

// TestSwapOnHoldFileBack: the file is back with Skarb running, and a balance
// read connects the wallet, with no password.
func TestSwapOnHoldFileBack(t *testing.T) { testSwapOnHold(t, true) }

func testSwapOnHold(t *testing.T, backWhileRunning bool) {
	r := newSwapRig(t)
	cpID := r.order(r.cp, "counterparty pass", false)
	t.Cleanup(func() {
		if t.Failed() {
			cancelBooked(t, r.cp, cpID)
		}
	})
	waitFor(t, "the counterparty's order booked", time.Minute, func() bool {
		ord, err := r.cp.Order(cpID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	id := r.order(r.h.core, hStartup, true)
	cpStatus := func() order.MatchStatus {
		ord, err := r.cp.Order(cpID)
		if err != nil || len(ord.Matches) == 0 {
			return order.NewlyMatched
		}
		return ord.Matches[0].Status
	}
	r.mined("Skarb's swap known to the maker", 3*time.Minute, func() bool { return cpStatus() >= order.TakerSwapCast })
	shutdown(r.h.mgr)
	r.mined("the maker's redeem", 3*time.Minute, func() bool { return cpStatus() >= order.MakerRedeemed })

	dbs, _ := filepath.Glob(filepath.Join(r.h.mgr.dexDir(), "assetdb", "btc", "*", "wallet.db"))
	if len(dbs) != 1 {
		t.Fatalf("core's BTC wallet database: %v, want one", dbs)
	}
	file, away := dbs[0], dbs[0]+".away"
	if !backWhileRunning {
		startWithFileHeld(t, r.h, file)
	}
	if err := os.Rename(file, away); err != nil {
		t.Fatal(err)
	}
	r.h = r.h.restart(t)
	look := func(when string) {
		st, m := r.h.core.WalletState(btc.BipID), r.match(id)
		active, _, err := r.h.core.ActiveOrders()
		if err != nil {
			t.Fatal(err)
		}
		held := active[vardexHosts[utils.Simulation]]
		for _, o := range held {
			t.Logf("%s: order %v ready %v; BTC wallet held %v running %v open %v; match %v active %v revoked %v redeem %v",
				when, o.ID, o.ReadyToTick, st != nil, st != nil && st.Running, st != nil && st.Open, m.Status, m.Active, m.Revoked, m.Redeem)
		}
		if len(held) != 1 || held[0].ReadyToTick {
			t.Errorf("%s: core's active orders %+v, want Skarb's one, not ready", when, held)
		}
		if rows := activeMatches(r.h.mgr); len(rows) != 1 || rows[0].OnHold != "BTC" {
			t.Errorf("%s: the quit warning's rows %+v, want one on hold for BTC", when, rows)
		}
		if open, err := r.h.mgr.TradingOpenOrders(); err != nil || len(open) != 1 || open[0].OnHold != "BTC" {
			t.Errorf("%s: open orders %+v, %v, want one on hold for BTC", when, open, err)
		}
	}
	idle := func(when string, d time.Duration) {
		t.Helper()
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(3 * time.Second) {
			mineVAR(t, 1)
			btcCtl(t, "mine-alpha", "1")
			if m := r.match(id); m.Redeem != nil {
				t.Fatalf("%s: redeemed with %v", when, m.Redeem)
			}
		}
	}
	look("file gone")
	idle("file gone", time.Minute)
	look("file gone, a minute later")
	if err := os.Rename(away, file); err != nil {
		t.Fatal(err)
	}
	if backWhileRunning {
		if _, err := r.h.core.AssetBalance(btc.BipID); err != nil {
			t.Fatal(err)
		}
		idle("file back, still running", time.Minute)
		look("file back, still running")
	}
	r.h = r.h.restart(t)
	if rows := activeMatches(r.h.mgr); len(rows) == 1 && rows[0].OnHold != "" {
		t.Errorf("the wallet open again: still on hold: %+v", rows)
	}
	r.mined("the redeem after the restart", 3*time.Minute, func() bool { return r.match(id).Redeem != nil })
	r.mined("the redeem confirmed", 3*time.Minute, func() bool { return activeMatches(r.h.mgr) == nil })
}
