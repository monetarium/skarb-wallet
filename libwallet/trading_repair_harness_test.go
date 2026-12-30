//go:build harness && !android && !ios

// Requires monetarium-dex's VAR, BTC, LTC and dcrdex simnet harnesses.

package libwallet

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.etcd.io/bbolt"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/btc"
	"decred.org/dcrdex/client/asset/ltc"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/client/db"
	"decred.org/dcrdex/dex"
	"decred.org/dcrdex/dex/config"
	"decred.org/dcrdex/dex/order"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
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

// damageHeaders writes over the last 20 block headers of core's wallet, with times
// far ahead. Neutrino then drops each peer, as a new header is older than those,
// and the sync stands still. With random times it goes on in about 3 of 10 runs.
func damageHeaders(t *testing.T, mgr *AssetsManager, sym string) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(mgr.dexDir(), "assetdb", sym, "*", "block_headers.bin"))
	if len(files) != 1 {
		t.Fatalf("the %s header files: %v, want one", sym, files)
	}
	fi, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	const damaged = 20 * 80
	if fi.Size() <= damaged {
		t.Fatalf("the %s header file has %d bytes", sym, fi.Size())
	}
	overwrite(t, files[0], fi.Size()-damaged, damaged)
	f, err := os.OpenFile(files[0], os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for at := fi.Size() - damaged; at < fi.Size(); at += 80 {
		if _, err := f.WriteAt([]byte{0xff, 0xff, 0xff, 0xff}, at+68); err != nil { // the header's time
			t.Fatal(err)
		}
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
	// Past OpenTrades' own wait it would be the last read's answer.
	rows, _ := r.h.mgr.dex.openTradesWithin(time.Minute, func() openTrades { return r.h.mgr.readOpenTrades(r.h.core) })
	coin := ""
	if want {
		coin = r.coin()
	}
	if len(rows) != 1 || rows[0].OnHold != coin || rows[0].Repairable != want {
		r.t.Errorf("%s: the quit warning's rows %+v, want one, on hold %v", when, rows, want)
	}
}

// redeemDue makes a match with Skarb, who sells VAR, as the taker, and closes
// Skarb with its swap out. The maker then redeems it: only Skarb's redeem is left.
func (r *repairRig) redeemDue() (id dex.Bytes) {
	r.t.Helper()
	cpID := r.order(r.cp, "counterparty pass", false)
	r.t.Cleanup(func() {
		if r.t.Failed() {
			cancelBooked(r.t, r.cp, cpID)
		}
	})
	waitFor(r.t, "the counterparty's order booked", time.Minute, func() bool {
		ord, err := r.cp.Order(cpID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	id = r.order(r.h.core, hStartup, true)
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
	return id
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
	id := r.redeemDue()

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
	if r.h.mgr.dex.repair.isRepaired(quote) {
		t.Error("a wrong password counts as a wallet made again")
	}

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
	if last := r.h.mgr.dex.open.Load(); last == nil || len(last.matches) != 1 || last.matches[0].OnHold != "" || last.matches[0].Repairable {
		t.Errorf("the last read, for when core is busy: %+v, want one match, not on hold", last)
	}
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
	if repaired, err := r.repairStuck(); repaired || !errors.Is(err, ErrTradingRepairOrders) {
		t.Errorf("an order booked: %v, %v", repaired, err)
	}
	cancelBooked(t, r.h.core, booked)

	id := r.trade(true, nil)
	r.mined("Skarb's swap", 2*time.Minute, func() bool { m := r.match(id); return m != nil && m.Swap != nil })
	if repaired, err := r.repairStuck(); !repaired || err != nil {
		t.Fatalf("a swap under way: %v, %v", repaired, err)
	}
	r.redeemed("after the repair", id)
	r.synced("redeemed")
}

func TestRepairFoundStuckBTC(t *testing.T) { testRepairFoundStuck(t, btc.BipID) }
func TestRepairFoundStuckLTC(t *testing.T) { testRepairFoundStuck(t, ltc.BipID) }

// testRepairFoundStuck: the wallet's last block headers are damaged while Skarb
// is closed with its redeem due. The wallet opens and does not sync, Skarb finds
// that by its own looks, here a second apart, the repair makes the wallet again,
// and Skarb redeems.
func testRepairFoundStuck(t *testing.T, quote uint32) {
	stuckTick = time.Second
	t.Cleanup(func() { stuckTick = time.Minute }) // after the managers' shutdowns, which end the looks
	r := newRepairRig(t, quote)
	id := r.redeemDue()
	damageHeaders(t, r.h.mgr, r.sym)
	mineAll(t)

	start := time.Now()
	r.h = r.h.restart(t)
	waitFor(t, "the wallet found stuck", 3*time.Minute, func() bool {
		return r.h.mgr.TradingWalletRepair(r.coin()) == RepairStuck
	})
	took := time.Since(start)
	t.Logf("found stuck %v after the start; the redeem before the repair: %v", took, r.match(id).Redeem)
	if took < stuckLooks*stuckTick {
		t.Errorf("found stuck after %v, before %d looks", took, stuckLooks)
	}
	if n := len(activeMatches(r.h.mgr)); n != 1 {
		t.Fatalf("%d active matches with the wallet stuck, want 1", n)
	}
	r.repair("found stuck")
	r.mined("the redeem confirmed", 3*time.Minute, func() bool { return activeMatches(r.h.mgr) == nil })
	if r.match(id).Redeem == nil {
		t.Error("the match ended without Skarb's redeem")
	}
	r.synced("redeemed")
	waitFor(t, "the repair over", time.Minute, func() bool {
		return r.h.mgr.TradingWalletRepair(r.coin()) == RepairNone
	})
}

// repairStuck repairs the open wallet, told to Skarb as stuck: anew each time, as
// Skarb's own look, once a minute, sees the real wallet synced and ends the count.
func (r *repairRig) repairStuck() (repaired bool, err error) {
	stuck := &core.WalletState{Running: true, Open: true, PeerCount: 1, SyncStatus: r.h.core.WalletState(r.quote).SyncStatus}
	for range stuckLooks + 1 {
		r.h.mgr.dex.repair.look(r.quote, stuck, true)
	}
	return r.h.mgr.dex.repair.run(&stuckStub{Core: r.h.core, id: r.quote, st: stuck}, r.quote, []byte(hStartup), plenty, noDB, func() {})
}

// trades matches Skarb, who sells VAR, with the counterparty. The maker's order
// is booked first.
func (r *repairRig) trades(skarbIsMaker bool) (id, cpID dex.Bytes) {
	r.t.Helper()
	skarb := func() dex.Bytes { id = r.order(r.h.core, hStartup, true); return id }
	cp := func() dex.Bytes { cpID = r.order(r.cp, "counterparty pass", false); return cpID }
	first, second, c := cp, skarb, r.cp
	if skarbIsMaker {
		first, second, c = skarb, cp, r.h.core
	}
	booked := first()
	r.t.Cleanup(func() {
		if r.t.Failed() {
			cancelBooked(r.t, c, booked)
		}
	})
	waitFor(r.t, "the maker's order booked", time.Minute, func() bool {
		ord, err := c.Order(booked)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	second()
	return id, cpID
}

// cpMatch is the counterparty's match of its order, empty until there is one.
func (r *repairRig) cpMatch(cpID dex.Bytes) *core.Match {
	ord, err := r.cp.Order(cpID)
	if err != nil || len(ord.Matches) == 0 {
		return new(core.Match)
	}
	return ord.Matches[0]
}

// repairMissed starts Skarb with a damaged wallet and the counterparty's swap
// not checked, and repairs it.
func (r *repairRig) repairMissed(id dex.Bytes) {
	r.t.Helper()
	overwrite(r.t, filepath.Join(r.folder(), "wallet.db"), 0, 64<<10)
	r.h = r.h.restart(r.t)
	r.state("damaged", RepairNotOpened)
	if r.match(id).CounterSwap != nil {
		r.t.Fatal("Skarb had checked the counterparty's swap before the quit")
	}
	r.repair("damaged")
}

// TestRepairMissedTakerSwap: Skarb, the maker, is closed as the counterparty
// swaps, and its BTC wallet does not open at the next start, whose login finds
// that swap. After the repair Skarb checks it and redeems.
func TestRepairMissedTakerSwap(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	id, cpID := r.trades(true)
	// The server has then answered Skarb's report of its swap too. Without that
	// answer stored, core reports the swap again and finds the other by that.
	waitFor(t, "Skarb's swap known to the counterparty", time.Minute, func() bool { return r.cpMatch(cpID).CounterSwap != nil })
	time.Sleep(time.Second)
	shutdown(r.h.mgr)
	r.mined("the counterparty's swap", time.Minute, func() bool { return r.cpMatch(cpID).Swap != nil })
	r.repairMissed(id)
	r.redeemed("after the repair", id)
}

// TestRepairMissedMakerSwap: the same with Skarb as the taker, closed as it is
// matched. The maker's swap takes the server about 3 s to announce. After the
// repair Skarb checks it, swaps and redeems.
func TestRepairMissedMakerSwap(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	id, cpID := r.trades(false)
	waitFor(t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	shutdown(r.h.mgr)
	waitFor(t, "the counterparty's swap", time.Minute, func() bool { return r.cpMatch(cpID).Swap != nil })
	r.repairMissed(id)
	if m := r.match(id); m.Side != order.Taker {
		t.Errorf("Skarb is the %v, want the taker", m.Side)
	}
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	r.mined("Skarb's redeem", 3*time.Minute, func() bool { return r.match(id).Redeem != nil })
}

// TestRepairAsSwapAnnounced: the counterparty's swap is announced while the
// repair has the BTC wallet out: from 1 s to about 5 s after the swap, and the
// server takes about 3 s. Skarb, the maker, checks it after the repair and redeems.
func TestRepairAsSwapAnnounced(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	id, cpID := r.trades(true)
	waitFor(t, "Skarb's swap known to the counterparty", time.Minute, func() bool { return r.cpMatch(cpID).CounterSwap != nil })
	mineVAR(t, 1)
	waitFor(t, "the counterparty's swap", time.Minute, func() bool { return r.cpMatch(cpID).Swap != nil })
	time.Sleep(time.Second)
	if r.match(id).CounterSwap != nil {
		t.Fatal("the counterparty's swap was announced before the repair")
	}
	if repaired, err := r.repairStuck(); !repaired || err != nil {
		t.Fatalf("the repair: %v, %v", repaired, err)
	}
	r.redeemed("after the repair", id)
}

// pauseVARMiner stops the VAR harness's own miner, a block every 15 s, until the
// test ends: with none, a taker's swap waits for the maker's block.
func pauseVARMiner(t *testing.T) {
	keys := func(k ...string) error {
		return exec.Command("tmux", append([]string{"send-keys", "-t", "var-harness:miner"}, k...)...).Run()
	}
	if err := keys("C-c"); err != nil {
		t.Logf("no VAR miner to pause: %v", err) // a harness started with NOMINER
		return
	}
	t.Cleanup(func() {
		if err := keys("while true; do ./mine-alpha 1; sleep 15; done", "C-m"); err != nil {
			t.Errorf("the VAR harness's miner is still off: %v", err)
		}
	})
}

// buys matches Skarb, the taker, who buys VAR and pays the quote coin. Its swap
// then waits until the test mines a VAR block.
func (r *repairRig) buys() (id dex.Bytes) {
	r.t.Helper()
	pauseVARMiner(r.t)
	cpID := r.order(r.cp, "counterparty pass", true)
	r.t.Cleanup(func() {
		if r.t.Failed() {
			cancelBooked(r.t, r.cp, cpID)
		}
	})
	waitFor(r.t, "the maker's order booked", time.Minute, func() bool {
		ord, err := r.cp.Order(cpID)
		return err == nil && ord.Status == order.OrderStatusBooked
	})
	id = r.order(r.h.core, hStartup, false)
	waitFor(r.t, "the match", time.Minute, func() bool { return r.match(id) != nil })
	return id
}

// TestRepairAsSwapDue: Skarb, the taker, pays BTC, and its swap falls due while
// a repair has the BTC wallet out: the maker's gets its block then. The swap
// goes out by itself, once, when the new wallet has found the coins. Core tries a
// failed swap again within the broadcast timeout anyway: a due time past it needs
// a server with one much shorter than the taker's lock time.
func TestRepairAsSwapDue(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	id := r.buys()
	waitFor(t, "the maker's swap", time.Minute, func() bool { return r.match(id).CounterSwap != nil })
	if r.match(id).Swap != nil {
		t.Fatal("Skarb's swap went out before the maker's had a block")
	}
	start := time.Now()
	repaired := make(chan error, 1)
	go func() {
		_, err := r.repairStuck()
		repaired <- err
	}()
	waitFor(t, "the wallet out", 10*time.Second, func() bool {
		st := r.h.core.WalletState(btc.BipID)
		return st == nil || !st.Running
	})
	mineVAR(t, 1)
	t.Logf("the maker's swap mined %v after the repair's start", time.Since(start))
	if err := <-repaired; err != nil {
		t.Fatal(err)
	}
	t.Logf("repaired in %v, Skarb's swap sent %v, state %d", time.Since(start), r.match(id).Swap != nil, r.h.mgr.TradingWalletRepair("BTC"))
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	t.Logf("Skarb's swap out %v after the repair's start", time.Since(start))
	r.mined("Skarb's redeem", 3*time.Minute, func() bool { return r.match(id).Redeem != nil })

	txs, err := r.h.core.TxHistory(btc.BipID, 0, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if swaps := len(slices.DeleteFunc(txs, func(tx *asset.WalletTransaction) bool { return tx.Type != asset.Swap })); swaps != 1 {
		t.Errorf("%d BTC contracts sent, want 1", swaps)
	}
	notes, _, err := r.h.core.Notifications(1000)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(slices.DeleteFunc(notes, func(n *db.Notification) bool { return n.Topic() != core.TopicSwapSendError })); n > 1 {
		t.Errorf("%d notes of a failed swap, want 1 at most", n)
	} else {
		t.Logf("%d notes of a failed swap", n)
	}
	r.synced("redeemed")
	for range syncedLooks {
		r.h.mgr.dex.repair.look(btc.BipID, r.h.core.WalletState(btc.BipID), true)
	}
	r.state("the swap sent", RepairNone)
}

// TestUnsentSwapHoldsCoins: Skarb, the taker, pays BTC; no block is mined, so its
// swap waits for the maker's. With BTC's wallet marked as made again, an order,
// a send and each use of a bond in BTC are refused: first as it syncs, then for
// the swap, which goes out in the end.
func TestUnsentSwapHoldsCoins(t *testing.T) {
	r := newRepairRig(t, btc.BipID)
	mgr := r.h.mgr
	addr, err := r.h.core.NewDepositAddress(btc.BipID)
	if err != nil {
		t.Fatal(err)
	}
	// A second coin: the order takes the first.
	available := func() uint64 {
		bal, err := r.h.core.AssetBalance(btc.BipID)
		if err != nil {
			return 0
		}
		return bal.Available
	}
	first := available()
	nativeCtl(t, "btc", "alpha", "sendtoaddress", addr, "0.1")
	r.mined("core's second BTC coin", nativeCredit, func() bool { return available() > first })
	id := r.buys()
	market := &TradingMarket{Base: "VAR", Quote: "BTC", BaseID: mon.BipID, QuoteID: btc.BipID}
	waits := func(when string, want WalletReadiness) {
		t.Helper()
		if wait, err := mgr.TradingWalletsReady(market); err != nil || wait.State != want || want != WalletReady && wait.Coin != "BTC" {
			t.Errorf("%s: an order waits for %+v, %v; want %d", when, wait, err, want)
		}
	}
	amount := func(when string, unread bool) uint64 {
		t.Helper()
		st, err := mgr.TradingBondStatus()
		if err != nil || st.Choice("BTC") == nil {
			t.Fatalf("%s: BTC's bond %+v, %v", when, st, err)
		}
		if c := st.Choice("BTC"); c.Unread != unread {
			t.Errorf("%s: BTC's bond choice %+v, want unread %v", when, c, unread)
		}
		return st.Choice("BTC").Amount
	}
	waits("before", WalletReady)
	bond := amount("before", false)

	repair := &mgr.dex.repair
	repair.setRepaired(btc.BipID, nil)
	amount("as it syncs, no swap noted", true)
	repair.setRepaired(btc.BipID, []string{r.match(id).MatchID.String()})
	waits("as it syncs", WalletSyncing)
	amount("as it syncs", true)
	for range syncedLooks {
		repair.look(btc.BipID, r.h.core.WalletState(btc.BipID), true)
	}
	r.state("synced", RepairRestart)
	waits("synced", WalletSwapUnsent)
	amount("synced", true)
	_, rate, err := mgr.TradingCoinSendFee("BTC", addr, 100_000, false)
	if err != nil {
		t.Fatal(err)
	}
	for use, do := range map[string]func() error{
		"a send": func() error {
			txid, err := mgr.TradingCoinSend("BTC", addr, 100_000, false, rate, hStartup)
			if txid != "" {
				t.Errorf("a send went out: %s", txid)
			}
			return err
		},
		"the renewal's coin":  func() error { return mgr.SetBondCoin("BTC", bond) },
		"a renewal turned on": func() error { return mgr.SetBondRenewal(true, "BTC", bond) },
		"an extra bond":       func() error { return mgr.CoverPenalties(1, "BTC", bond) },
	} {
		if err := do(); !errors.Is(err, ErrTradingSwapUnsent) {
			t.Errorf("%s: %v, want it refused for the swap", use, err)
		}
	}
	if r.match(id).Swap != nil {
		t.Fatal("Skarb's swap went out before the checks ended")
	}
	r.mined("Skarb's swap", 2*time.Minute, func() bool { return r.match(id).Swap != nil })
	waits("the swap sent", WalletReady)
	r.state("the swap sent", RepairNone)
	r.mined("Skarb's redeem", 3*time.Minute, func() bool { return r.match(id).Redeem != nil })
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

// testRepairFiles, with no swap: a wallet with short header files or a damaged
// key or coin does not open and is made again; one whose file another program holds is left as it is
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

	// Sound files with damage inside: the wallet connects, and does not unlock
	// or give its balance. Trading starts without it.
	for _, c := range []struct {
		when   string
		open   bool
		damage func(tx *bbolt.Tx) error
	}{
		{"a damaged key", false, func(tx *bbolt.Tx) error {
			main := tx.Bucket([]byte("waddrmgr")).Bucket([]byte("main"))
			b := make([]byte, len(main.Get([]byte("mpriv"))))
			rand.Read(b)
			return main.Put([]byte("mpriv"), b)
		}},
		{"a damaged coin", true, func(tx *bbolt.Tx) error {
			return tx.Bucket([]byte("wtxmgr")).Bucket([]byte("u")).Put([]byte{1}, []byte{1})
		}},
	} {
		shutdown(r.h.mgr)
		d, err := bbolt.Open(filepath.Join(r.folder(), "wallet.db"), 0o600, &bbolt.Options{Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		err = d.Update(c.damage)
		if cerr := d.Close(); err != nil || cerr != nil {
			t.Fatal(err, cerr)
		}
		r.h = r.h.restart(t)
		if st := r.h.mgr.runningCore().WalletState(quote); st == nil || !st.Running || st.Open != c.open {
			t.Errorf("%s: the wallet is %+v, want it connected, open %v", c.when, st, c.open)
		}
		r.state(c.when, RepairNotOpened)
		r.repair(c.when)
		r.synced(c.when)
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

// TestRepairCutShortTurnOn: a restore's turn-on is cut short at the wallets'
// sync, and BTC's last block headers are then damaged, so that its sync stands
// still, here by looks told to Skarb. The next start waits for it, holding the
// turn-on lock; the repair runs beside that wait, and the restore then finds the
// account and its bond.
func TestRepairCutShortTurnOn(t *testing.T) {
	old := newTradingHarness(t)
	old.postBond(t)
	bond := old.bondIDs(t)
	seed, err := old.w.DecryptSeed(hSpend)
	if err != nil {
		t.Fatal(err)
	}
	shutdown(old.mgr)

	mgr := newHarnessManager(t)
	rw := restoreSynced(t, mgr, "restored", seed)
	var cut sync.Once
	turnOn := make(chan error, 1)
	go func() {
		turnOn <- mgr.TurnOnTrading(rw.GetWalletID(), hSpend, hStartup, func(p TradingProgress) {
			if slices.ContainsFunc(p.Syncs, func(s WalletSync) bool { return s.Symbol == "BTC" && s.Synced }) {
				cut.Do(func() {
					done := mgr.coreDone()
					go shutdown(mgr)
					<-done
				})
			}
		})
	}()
	select {
	case err := <-turnOn:
		if err == nil {
			t.Fatal("the turn-on finished")
		}
	case <-time.After(5 * time.Minute):
		t.Fatal("the turn-on cut short did not return")
	}
	shutdown(mgr) // waits for the one under way

	damageHeaders(t, mgr, "btc")
	mineAll(t)

	dir := filepath.Dir(mgr.params.RootDir) // RootDir is under the network's folder
	mgr, err = NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdown(mgr) })
	if err := mgr.OpenWallets(hStartup); err != nil {
		t.Fatal(err)
	}
	w := mgr.WalletWithID(rw.GetWalletID()).(*dcr.Asset)
	w.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "127.0.0.1:19660;127.0.0.1:19670")
	if err := w.SpvSync(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the reopened wallet's sync", 2*time.Minute, w.IsSynced)
	if err := mgr.StartTrading(hStartup, nil); err != nil {
		t.Fatal(err)
	}
	h := &tradingHarness{mgr: mgr, w: w, core: mgr.dex.core}
	h.ltcSynced(t)
	time.Sleep(20 * time.Second) // a sound BTC wallet syncs within these on simnet
	st := h.core.WalletState(btc.BipID)
	if st == nil || !st.Running || st.Synced || st.SyncStatus == nil {
		t.Fatalf("BTC's wallet with damaged headers: %+v, want it running and not synced", st)
	}
	if mgr.dex.turnOn.TryLock() {
		mgr.dex.turnOn.Unlock()
		t.Fatal("the start does not wait for the stuck wallet")
	}
	for range stuckLooks + 1 {
		mgr.dex.repair.look(btc.BipID, st, true)
	}
	if got := mgr.TradingWalletRepair("BTC"); got != RepairStuck {
		t.Fatalf("state %d, want stuck", got)
	}
	start := time.Now()
	if repaired, err := mgr.RepairTradingWallet("BTC", hStartup); !repaired || err != nil {
		t.Fatalf("the repair beside the start's wait: %v, %v", repaired, err)
	}
	t.Logf("repaired in %v", time.Since(start))
	waitFor(t, "the restore finished", 5*time.Minute, func() bool {
		if !mgr.dex.turnOn.TryLock() {
			return false
		}
		mgr.dex.turnOn.Unlock()
		return true
	})
	h.holdsAccount(t, "after the repair")
	if ids := h.bondIDs(t); !slices.Contains(ids, bond[0]) {
		t.Errorf("core's bonds %v, want %s", ids, bond[0])
	}
}
