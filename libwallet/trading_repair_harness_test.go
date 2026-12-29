//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/config"
	"decred.org/dcrdex/dex/order"
)

// repairRig is a swapRig against BTC or LTC, core's native wallet of which
// gets damaged.
type repairRig struct {
	*swapRig
	sym string // "btc" or "ltc"
}

func newRepairRig(t *testing.T, quote uint32) *repairRig {
	t.Helper()
	r := &repairRig{swapRig: newSwapRig(t), sym: dex.BipIDSymbol(quote)}
	if r.quote = quote; quote == btc.BipID {
		return r
	}
	home, _ := os.UserHomeDir()
	cfg, err := config.Parse(filepath.Join(home, "dextest", "ltc", "beta", "beta.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.cp.CreateWallet([]byte("counterparty pass"), []byte("abc"), &core.WalletForm{AssetID: ltc.BipID, Type: "litecoindRPC", Config: cfg}); err != nil {
		t.Fatal(err)
	}
	r.h.ltcSynced(t)
	addr, err := r.h.core.NewDepositAddress(ltc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	nativeCtl(t, "ltc", "alpha", "sendtoaddress", addr, "0.1")
	r.mined("core's LTC", nativeCredit, func() bool {
		bal, err := r.h.core.AssetBalance(ltc.BipID)
		return err == nil && bal.Available > 0
	})
	return r
}

func (r *repairRig) coin() string { return coinSymbol(r.quote) }

// folder is the wallet's, with its files.
func (r *repairRig) folder() string {
	r.t.Helper()
	dbs, _ := filepath.Glob(filepath.Join(r.h.mgr.dexDir(), "assetdb", r.sym, "*", "wallet.db"))
	if len(dbs) != 1 {
		r.t.Fatalf("core's %s wallet database: %v, want one", r.sym, dbs)
	}
	return filepath.Dir(dbs[0])
}

func overwrite(t *testing.T, file string, from, n int64) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := make([]byte, n)
	rand.Read(b)
	if _, err := f.WriteAt(b, from); err != nil {
		t.Fatal(err)
	}
}

func (r *repairRig) state(when string, want WalletRepair) {
	r.t.Helper()
	if got := r.h.mgr.TradingWalletRepair(r.coin()); got != want {
		r.t.Errorf("%s: state %d, want %d", when, got, want)
	}
}

// repair repairs the wallet and checks that it was made again and scans.
func (r *repairRig) repair(when string) {
	r.t.Helper()
	start := time.Now()
	repaired, err := r.h.mgr.RepairTradingWallet(r.coin(), hStartup)
	if err != nil || !repaired {
		r.t.Fatalf("%s: made again %v, %v", when, repaired, err)
	}
	r.t.Logf("%s: repaired in %v", when, time.Since(start))
	r.state(when, RepairScanning)
	if backups, _ := filepath.Glob(filepath.Join(r.h.mgr.dexDir(), "assetdb-backup", r.sym, "*")); len(backups) == 0 {
		r.t.Errorf("%s: no backup of the old files", when)
	}
}

func (r *repairRig) synced(when string) {
	r.t.Helper()
	r.mined(when+": the wallet synced", 3*time.Minute, func() bool {
		st := r.h.core.WalletState(r.quote)
		return st != nil && st.Synced
	})
}

// held is whether the quit warning has Skarb's one match on hold for the
// wallet, to repair.
func (r *repairRig) held(when string, want bool) {
	r.t.Helper()
	rows := activeMatches(r.h.mgr)
	coin := ""
	if want {
		coin = r.coin()
	}
	if len(rows) != 1 || rows[0].OnHold != coin || rows[0].Repairable != want {
		r.t.Errorf("%s: the quit warning's rows %+v, want one, on hold %v", when, rows, want)
	}
}

func TestRepairRedeemBTC(t *testing.T) { testRepairRedeem(t, btc.BipID) }
func TestRepairRedeemLTC(t *testing.T) { testRepairRedeem(t, ltc.BipID) }

// testRepairRedeem: Skarb, the taker, quits with its swap out and the maker
// redeems it. The wallet's database is damaged. At the next start the match is
// on hold; a repair with a wrong password, with the files held and with a
// backup folder that cannot be written each fail and leave the wallet to be
// repaired; the next one makes it again, and Skarb redeems.
func testRepairRedeem(t *testing.T, quote uint32) {
	r := newRepairRig(t, quote)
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

	folder := r.folder()
	overwrite(t, filepath.Join(folder, "wallet.db"), 0, 64<<10)
	r.h = r.h.restart(t)
	r.state("damaged", RepairNotOpened)
	r.held("damaged", true)
	if _, err := r.h.mgr.TradingCoinWallet(r.coin()); !errors.Is(err, ErrTradingWalletNotOpened) {
		t.Errorf("the coin page's read: %v", err)
	}

	if repaired, err := r.h.mgr.RepairTradingWallet(r.coin(), "wrong"); repaired || err == nil {
		t.Errorf("a wrong password: %v, %v", repaired, err)
	}
	r.state("a wrong password", RepairNotOpened)

	backup := filepath.Join(r.h.mgr.dexDir(), "assetdb-backup")
	if err := os.WriteFile(backup, nil, 0o600); err != nil { // no folder can be made there
		t.Fatal(err)
	}
	if repaired, err := r.h.mgr.RepairTradingWallet(r.coin(), hStartup); repaired || err == nil {
		t.Errorf("no backup folder: %v, %v", repaired, err)
	} else {
		t.Logf("no backup folder: %v", err)
	}
	if err := os.Remove(backup); err != nil {
		t.Fatal(err)
	}
	r.state("no backup folder", RepairNotOpened)
	r.held("no backup folder", true)

	r.repair("the second try")
	r.held("repaired", false)
	r.mined("the redeem", 3*time.Minute, func() bool { return r.match(id).Redeem != nil })
	r.mined("the redeem confirmed", 3*time.Minute, func() bool { return activeMatches(r.h.mgr) == nil })
	r.synced("redeemed")
}

func TestRepairRefundBTC(t *testing.T) { testRepairRefund(t, btc.BipID) }
func TestRepairRefundLTC(t *testing.T) { testRepairRefund(t, ltc.BipID) }

// testRepairRefund: Skarb, the maker, buys VAR from a counterparty that quits
// once matched, and quits with its swap out. The wallet's database is gone, the
// repair makes it again, Skarb quits during the scan, and the next start
// refunds.
func testRepairRefund(t *testing.T, quote uint32) {
	r := newRepairRig(t, quote)
	id := r.trade(false, nil)
	waitFor(t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	r.stopCp()
	r.maker("refund", id)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	shutdown(r.h.mgr)
	if err := os.Remove(filepath.Join(r.folder(), "wallet.db")); err != nil {
		t.Fatal(err)
	}
	r.h = r.h.restart(t)
	r.state("file gone", RepairNotOpened)
	r.held("file gone", true)
	r.repair("file gone")
	r.held("repaired", false)
	r.h = r.h.restart(t) // during the scan
	r.held("after a quit during the scan", false)
	r.mined("the refund", 6*time.Minute, func() bool { return r.match(id).Refund != nil })
	r.synced("refunded")
	r.state("refunded", RepairNone)
}

func TestRepairStuckBTC(t *testing.T) { testRepairStuck(t, btc.BipID) }
func TestRepairStuckLTC(t *testing.T) { testRepairStuck(t, ltc.BipID) }

// testRepairStuck: a wallet that is open but does not sync, here by a height
// and a sync told to Skarb, is not repaired under a booked order; with a swap
// under way it is, and Skarb, the maker, redeems.
func testRepairStuck(t *testing.T, quote uint32) {
	r := newRepairRig(t, quote)
	booked := r.order(r.h.core, hStartup, true)
	waitFor(t, "the order booked", time.Minute, func() bool {
		ord, err := r.h.core.Order(booked)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	st := r.h.core.WalletState(quote)
	stuck := &core.WalletState{Running: true, Open: true, PeerCount: 1, SyncStatus: st.SyncStatus}
	stuckCore := &stuckStub{Core: r.h.core, id: quote, st: stuck}
	for range stuckLooks + 1 {
		r.h.mgr.dex.repair.look(quote, stuck, true)
	}
	run := func() (bool, error) { return r.h.mgr.dex.repair.run(stuckCore, quote, []byte(hStartup), plenty) }
	if repaired, err := run(); repaired || !errors.Is(err, ErrTradingRepairOrders) {
		t.Errorf("an order booked: %v, %v", repaired, err)
	}
	cancelBooked(t, r.h.core, booked)

	id := r.trade(true, nil)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { m := r.match(id); return m != nil && m.Swap != nil })
	if repaired, err := run(); !repaired || err != nil {
		t.Fatalf("a swap under way: %v, %v", repaired, err)
	}
	r.redeemed("after the repair", id)
	r.synced("redeemed")
}

// stuckStub is core with one wallet told as stuck until its repair.
type stuckStub struct {
	*core.Core
	id uint32
	st *core.WalletState
}

func (s *stuckStub) WalletState(id uint32) *core.WalletState {
	if id == s.id && s.st != nil {
		return s.st
	}
	return s.Core.WalletState(id)
}

func (s *stuckStub) RecoverWallet(id uint32, pw []byte, force bool) error {
	s.st = nil
	return s.Core.RecoverWallet(id, pw, force)
}

func TestRepairFilesBTC(t *testing.T) { testRepairFiles(t, btc.BipID) }
func TestRepairFilesLTC(t *testing.T) { testRepairFiles(t, ltc.BipID) }

// testRepairFiles, with no swap: a wallet with short header files does not
// open and is made again; one whose file another program holds is left as it is
// and opens once that ends; a quit during the repair leaves a wallet that opens
// or can be repaired.
func testRepairFiles(t *testing.T, quote uint32) {
	h := newTradingHarness(t)
	h.ltcSynced(t)
	r := &repairRig{swapRig: &swapRig{t: t, h: h, quote: quote}, sym: dex.BipIDSymbol(quote)}

	for _, file := range []string{"block_headers.bin", "reg_filter_headers.bin"} {
		shutdown(r.h.mgr)
		if err := os.Truncate(filepath.Join(r.folder(), file), 1000); err != nil {
			t.Fatal(err)
		}
		r.h = r.h.restart(t)
		r.state("short "+file, RepairNotOpened)
		r.repair("short " + file)
		r.synced("short " + file)
	}

	// Held: a second Skarb's open has the lock core asks for.
	shutdown(r.h.mgr)
	db := filepath.Join(r.folder(), "wallet.db")
	f, err := os.OpenFile(db, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	r.h = r.h.restart(t)
	r.state("file held", RepairNotOpened)
	if repaired, err := r.h.mgr.RepairTradingWallet(r.coin(), hStartup); repaired || !errors.Is(err, ErrTradingWalletInUse) {
		t.Errorf("file held: %v, %v", repaired, err)
	}
	if _, err := os.Stat(db); err != nil {
		t.Errorf("the held file was moved: %v", err)
	}
	f.Close()
	if repaired, err := r.h.mgr.RepairTradingWallet(r.coin(), hStartup); repaired || err != nil {
		t.Errorf("file free again: %v, %v, want the wallet opened", repaired, err)
	}
	r.state("opened", RepairNone)

	// Quits at several moments of a repair.
	for _, after := range []time.Duration{50 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second} {
		when := fmt.Sprintf("a quit %v into the repair", after)
		shutdown(r.h.mgr)
		if err := os.Remove(filepath.Join(r.folder(), "wallet.db")); err != nil {
			t.Fatal(err)
		}
		r.h = r.h.restart(t)
		over := make(chan error, 1)
		go func(mgr *AssetsManager) {
			repaired, err := mgr.RepairTradingWallet(r.coin(), hStartup)
			over <- fmt.Errorf("made again %v, %v", repaired, err)
		}(r.h.mgr)
		time.Sleep(after)
		start := time.Now()
		shutdown(r.h.mgr)
		t.Logf("%s: the quit took %v; %v", when, time.Since(start), <-over)
		r.h = r.h.restart(t)
		switch got := r.h.mgr.TradingWalletRepair(r.coin()); got {
		case RepairNotOpened:
			r.repair(when)
		case RepairNone:
		default:
			t.Errorf("%s: state %d", when, got)
		}
		r.synced(when)
	}
}
