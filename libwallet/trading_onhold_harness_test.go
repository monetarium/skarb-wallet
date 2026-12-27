//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// TestSwapOnHold: Skarb, the taker, quits with its swap out, the maker
// redeems it, and Skarb starts with the file of core's BTC wallet gone. Core
// holds the match and redeems nothing. With the file back and a restart the
// redeem goes out.
func TestSwapOnHold(t *testing.T) { testSwapOnHold(t, false) }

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
