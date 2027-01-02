//go:build !android && !ios

package libwallet

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"decred.org/dcrdex/client/asset"
	"decred.org/dcrdex/client/asset/mon"
	"decred.org/dcrdex/client/core"
	"decred.org/dcrdex/dex"
	"github.com/shirou/gopsutil/disk"
)

// repairSpace is the free disk space a repair needs, in bytes: the new wallet
// grows to 0.8 to 0.95 GB on mainnet, and the old files stay beside it.
const repairSpace = 1_500_000_000

// scanSpace is what the other coin's repaired wallet can still grow by while it
// scans.
const scanSpace = 1_000_000_000

// A wallet's sync stands still after stuckLooks looks, stuckTick apart, with the
// computer online and no new block; looks offline in between do not count. A
// sound one gets headers every few seconds and scans 2,000 blocks a minute, or in
// more on a slow line.
//
// A repaired wallet has synced once syncedLooks looks in a row found it so: the
// LTC wallet reports a batch of 2,000 blocks before it has scanned it.
const (
	stuckLooks  = 30
	syncedLooks = 3
)

// stuckTick is a variable for tests.
var stuckTick = time.Minute

// repairCore is what a repair uses of core.
type repairCore interface {
	WalletState(assetID uint32) *core.WalletState
	OpenWallet(assetID uint32, appPW []byte) error
	RecoverWallet(assetID uint32, appPW []byte, force bool) error
	ActiveOrders() (map[string][]*core.Order, map[string][]*core.InFlightOrder, error)
}

// repairState is what the running core's wallets went through.
type repairState struct {
	mu      sync.Mutex
	running map[uint32]bool
	// repaired are the coins repaired and not synced since, or with a swap
	// that waits for a restart: the matches whose own swap was not sent before
	// the sync.
	repaired map[uint32][]string
	// failed are those of repaired whose repair ended in an error. Their files
	// may be new all the same, if only the new wallet's connect failed.
	failed map[uint32]bool
	// broken are the wallets that connect, but whose unlock or balance's read
	// fails: damage that the check of the files at the open does not see.
	broken map[uint32]bool
	looks  map[uint32]syncLook

	// waiting is whether a turn-on waits for the wallets' syncs: one repair at a
	// time then runs beside it, the turn-on lock held by the wait.
	waiting bool
	beside  chan struct{} // closed as that repair ends; nil with none
	turns   int           // the begins and ends of such repairs
}

// startBeside starts a repair beside a turn-on's wait, which does not end before
// end is called. ok is false with no such wait, or another repair in it.
func (r *repairState) startBeside() (end func(), ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.waiting || r.beside != nil {
		return nil, false
	}
	done := make(chan struct{})
	r.beside = done
	r.turns++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.beside = nil
		r.turns++
		close(done)
	}, true
}

// startWait lets repairs in beside a turn-on's wait.
func (r *repairState) startWait() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting = true
}

func (r *repairState) turn() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns
}

// endWait ends the wait, unless a repair runs or ran since turn: the states read
// since are then of a wallet that is gone.
func (r *repairState) endWait(turn int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.beside != nil || r.turns != turn {
		return false
	}
	r.waiting = false
	return true
}

// quitWait ends the wait as core stopped, once the repair beside it returned: a
// shutdown closes the databases after the turn-on lock is free.
func (r *repairState) quitWait() {
	r.mu.Lock()
	r.waiting = false
	beside := r.beside
	r.mu.Unlock()
	if beside != nil {
		<-beside
	}
}

// syncLook is a height, how many looks in a row found the wallet at it, and how
// many found it synced.
type syncLook struct {
	blocks    uint64
	n, synced int
}

// online is whether any of core's wallets has a peer. The stuck wallet's own
// peers do not tell: neutrino drops each one whose headers do not connect to
// its damaged ones.
func online(state func(uint32) *core.WalletState) bool {
	return slices.ContainsFunc(append([]uint32{mon.BipID}, nativeWallets...), func(id uint32) bool {
		st := state(id)
		return st != nil && st.PeerCount > 0
	})
}

// openHeld is core whose OpenWallet a shutdown waits for: a stop of core leaves
// a wallet still opening open, and its files held through a network switch.
type openHeld struct {
	*core.Core
	mgr *AssetsManager
}

func (c openHeld) OpenWallet(assetID uint32, appPW []byte) error {
	c.mgr.passChange.Lock()
	defer c.mgr.passChange.Unlock()
	if c.mgr.runningCore() != c.Core {
		return ErrTradingNotRunning
	}
	return c.Core.OpenWallet(assetID, appPW)
}

// TradingWalletRepair is where a coin's wallet stands with a repair. It can
// wait for a busy core: not for a frame.
func (mgr *AssetsManager) TradingWalletRepair(symbol string) WalletRepair {
	c, id, err := mgr.coinCore(symbol)
	if err != nil || mgr.dex.unloaded.Load() == nil { // during a login the wallets are still closed
		return RepairNone
	}
	return mgr.dex.repair.state(c, id)
}

// RepairTradingWallet opens a coin's wallet that did not open or, if its files
// are damaged or missing, or its sync stands still, sets them aside and makes
// the wallet again from the seed; core's swaps under way then go on. repaired is
// false for a wallet that only had to be opened. The new wallet still has to
// sync. Core checks the startup passphrase, its app password.
//
// No login runs beside it: an order that one loads meanwhile would be left out
// until the next start.
func (mgr *AssetsManager) RepairTradingWallet(symbol, startupPass string) (repaired bool, err error) {
	if startupPass == "" {
		return false, ErrStartupPassphraseRequired
	}
	unlock, ok := mgr.lockRepair()
	if !ok {
		return false, ErrTradingTurningOn
	}
	defer unlock()
	c, id, err := mgr.coinCore(symbol)
	if err != nil {
		return false, err
	}
	if mgr.dex.unloaded.Load() == nil { // a reset's core, not logged in
		return false, ErrTradingNotRunning
	}
	repaired, err = mgr.dex.repair.run(openHeld{c, mgr}, id, []byte(startupPass), func() (uint64, error) {
		u, err := disk.Usage(mgr.dexDir())
		if err != nil {
			return 0, err
		}
		return u.Free, nil
	}, func() os.FileInfo {
		return walletDB(filepath.Join(mgr.dexDir(), "assetdb", dex.BipIDSymbol(id)))
	}, func() { mgr.dex.holdOff(coinSymbol(id)) })
	log.Infof("Repair of the DEX's %s wallet: made again %v, error: %v", symbol, repaired, err)
	return repaired, err
}

// walletDB is the wallet.db in the folder of a coin, with its identity read; nil
// if there is none, or it cannot be read.
func walletDB(folder string) os.FileInfo {
	files, _ := filepath.Glob(filepath.Join(folder, "*", "wallet.db"))
	if len(files) != 1 {
		return nil
	}
	fi, err := os.Stat(files[0])
	// Windows reads the identity at the first SameFile, from the path: after a
	// move that would be the new file's.
	if err != nil || !os.SameFile(fi, fi) {
		return nil
	}
	return fi
}

// lockRepair keeps logins, turn-ons, resets and other repairs out until unlock. A
// turn-on that only waits for the wallets' syncs lets it in: with a stuck wallet
// that wait has no other end.
func (mgr *AssetsManager) lockRepair() (unlock func(), ok bool) {
	if mgr.dex.turnOn.TryLock() {
		return mgr.dex.turnOn.Unlock, true
	}
	return mgr.dex.repair.startBeside()
}

// closedWallet is whether core can do nothing with the wallet: not connected,
// or connected since by a read without the password.
func closedWallet(st *core.WalletState) bool { return notOpened(st) || !st.Open }

// open opens core's native wallet with the password. One left open with an error
// is broken: its balance does not read. With the balance read since, the error is
// of core's own database, and the wallet is sound.
func (r *repairState) open(c repairCore, id uint32, appPW []byte) error {
	start := time.Now()
	err := c.OpenWallet(id, appPW)
	if errors.Is(err, ErrTradingNotRunning) {
		return err
	}
	st := c.WalletState(id)
	if err != nil && !closedWallet(st) && st.Balance != nil && st.Balance.Balance != nil && !st.Balance.Stamp.Before(start) {
		log.Errorf("The DEX's %s wallet opened, with an error: %v", coinSymbol(id), err)
		err = nil
	}
	r.setBroken(id, err != nil && !closedWallet(st))
	return err
}

// run repairs the wallet. free is the free disk space, and db the wallet's
// wallet.db, nil with none. opened is called with the wallet open, before the
// repair counts as over.
func (r *repairState) run(c repairCore, id uint32, appPW []byte, free func() (uint64, error), db func() os.FileInfo, opened func()) (repaired bool, err error) {
	r.setRunning(id, true)
	defer func() {
		if err == nil {
			opened()
		}
		r.setRunning(id, false)
	}()
	st := c.WalletState(id)
	if st == nil {
		return false, ErrTradingWalletNotLoaded
	}
	toOpen := closedWallet(st) || r.isBroken(id)
	if toOpen {
		err := r.open(c, id, appPW)
		if errors.Is(err, asset.ErrWalletInUse) {
			return false, ErrTradingWalletInUse
		}
		if errors.Is(err, ErrTradingNotRunning) {
			return false, err
		}
		if err == nil {
			// After a repair that failed it can be the new files that opened,
			// which still have to sync.
			return r.isRepaired(id), nil
		}
		log.Errorf("The DEX's %s wallet does not open, making it again: %v", coinSymbol(id), err)
		st = c.WalletState(id)
	} else if !r.stuck(id, st, online(c.WalletState)) {
		return false, nil
	}
	orders, _, err := c.ActiveOrders()
	if err != nil {
		return false, fmt.Errorf("reading the DEX's orders: %w", err)
	}
	if !closedWallet(st) && bookedIn(orders, id) {
		return false, ErrTradingRepairOrders
	}
	if n, err := free(); err != nil {
		log.Errorf("Reading the free disk space: %v", err)
	} else if n < r.spaceFor(id) {
		return false, ErrTradingRepairSpace
	}
	unsent := unsentSwaps(orders, id)
	old := db()
	err = c.RecoverWallet(id, appPW, true)
	if err == nil {
		r.setRepaired(id, unsent)
		r.setBroken(id, false)
		return true, nil
	}
	st = c.WalletState(id)
	// Core moves wallet.db last: with the same one there, the old wallet is
	// still in place, and core has its coins set aside as before.
	if !os.SameFile(old, db()) {
		r.setRepaired(id, unsent)
		// Connected and locked, the new wallet is in place: only its unlock failed.
		if notOpened(st) || st.Open {
			r.setFailed(id)
		}
	}
	if !toOpen && !closedWallet(st) { // the wallet core held before, connected again
		r.stillStuck(id, st)
	}
	if errors.Is(err, asset.ErrWalletInUse) {
		return false, ErrTradingWalletInUse
	}
	return false, err
}

// setRepaired starts the wait for a repaired wallet's sync.
func (r *repairState) setRepaired(id uint32, unsent []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.repaired == nil {
		r.repaired = make(map[uint32][]string)
	}
	r.repaired[id] = unsent
	delete(r.failed, id)
	delete(r.looks, id)
}

func (r *repairState) setFailed(id uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failed == nil {
		r.failed = make(map[uint32]bool)
	}
	r.failed[id] = true
}

func (r *repairState) setBroken(id uint32, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.broken == nil {
		r.broken = make(map[uint32]bool)
	}
	r.broken[id] = on
}

func (r *repairState) isBroken(id uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.broken[id]
}

func (r *repairState) isRepaired(id uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, repaired := r.repaired[id]
	return repaired
}

// spaceFor is the free disk space a repair of the coin's wallet needs.
func (r *repairState) spaceFor(id uint32) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	for other := range r.repaired {
		if other != id && r.looks[other].synced < syncedLooks {
			return repairSpace + scanSpace
		}
	}
	return repairSpace
}

// bookedIn is whether an order of the coin can still match.
func bookedIn(orders map[string][]*core.Order, id uint32) bool {
	for _, ords := range orders {
		of := slices.DeleteFunc(slices.Clone(ords), func(o *core.Order) bool { return o.BaseID != id && o.QuoteID != id })
		if matchableOrders(map[string][]*core.Order{"": of}) > 0 {
			return true
		}
	}
	return false
}

// unsentSwaps are the running matches whose own swap, in the coin, is not sent.
// Core looks for the coins of such a swap at a login only, and a wallet made
// again has none before its scan. Not so in an order whose swap before it is on
// record and not sent: core looks for that one's change itself.
func unsentSwaps(orders map[string][]*core.Order, id uint32) (matches []string) {
	for _, ords := range orders {
		for _, o := range ords {
			if from := map[bool]uint32{true: o.BaseID, false: o.QuoteID}[o.Sell]; from != id ||
				slices.ContainsFunc(o.Matches, func(m *core.Match) bool { return m.Active && m.SwapUnsent }) {
				continue
			}
			for _, m := range o.Matches {
				if m.Active && !m.IsCancel && !m.Revoked && m.Swap == nil {
					matches = append(matches, m.MatchID.String())
				}
			}
		}
	}
	return matches
}

func (r *repairState) state(c repairCore, id uint32) WalletRepair {
	if r.isRunning(id) {
		return RepairRunning
	}
	st := c.WalletState(id)
	switch {
	case st == nil:
		return RepairNone
	case closedWallet(st) || r.isBroken(id):
		return RepairNotOpened
	}
	r.mu.Lock()
	_, repaired := r.repaired[id]
	failed := r.failed[id]
	r.mu.Unlock()
	switch {
	case r.stuck(id, st, online(c.WalletState)):
		if repaired && !failed {
			return RepairScanStuck
		}
		return RepairStuck
	case r.scans(id):
		return RepairScanning
	case repaired:
		if left, err := r.unsentLeft(c, id); err != nil {
			log.Errorf("After a repair: %v", err)
			return RepairNone
		} else if left {
			return RepairRestart
		}
		r.mu.Lock()
		delete(r.repaired, id)
		r.mu.Unlock()
	}
	return RepairNone
}

// scans is whether a repaired wallet has not synced since: its balance is not
// complete.
func (r *repairState) scans(id uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, repaired := r.repaired[id]
	return repaired && r.looks[id].synced < syncedLooks
}

// unsentLeft is whether a match noted at the coin's repair still waits for the
// user's swap. The new wallet does not set its coins aside.
func (r *repairState) unsentLeft(c repairCore, id uint32) (bool, error) {
	r.mu.Lock()
	noted := r.repaired[id]
	r.mu.Unlock()
	if len(noted) == 0 {
		return false, nil
	}
	orders, _, err := c.ActiveOrders()
	if err != nil {
		return false, fmt.Errorf("reading the DEX's orders: %w", err)
	}
	return slices.ContainsFunc(unsentSwaps(orders, id), func(m string) bool { return slices.Contains(noted, m) }), nil
}

// spendable refuses a use of the coin while a swap not sent yet needs it.
func (r *repairState) spendable(c repairCore, id uint32) error {
	left, err := r.unsentLeft(c, id)
	if left {
		return ErrTradingSwapUnsent
	}
	if err != nil || !r.scans(id) {
		return err
	}
	// Core sends a swap on record by itself, but sets its coins and its change aside
	// only at the tick (90 s apart on mainnet) after the scan has found them.
	orders, _, err := c.ActiveOrders()
	if err != nil {
		return fmt.Errorf("reading the DEX's orders: %w", err)
	}
	for _, ords := range orders {
		for _, o := range ords {
			if from := map[bool]uint32{true: o.BaseID, false: o.QuoteID}[o.Sell]; from == id && slices.ContainsFunc(o.Matches, func(m *core.Match) bool {
				return m.Active && m.SwapUnsent && !m.Revoked
			}) {
				return ErrTradingSwapUnsent
			}
		}
	}
	return nil
}

// settling is the market's locked, broken or repaired wallet that an order has to wait
// for though core has both ready.
func (r *repairState) settling(c repairCore, m *TradingMarket) WalletWait {
	for _, id := range []uint32{m.BaseID, m.QuoteID} {
		if slices.Contains(nativeWallets, id) && (r.isBroken(id) || closedWallet(c.WalletState(id))) {
			return WalletWait{Coin: coinSymbol(id), State: WalletNotOpened}
		}
		if r.scans(id) {
			return WalletWait{Coin: coinSymbol(id), State: WalletSyncing, Percent: -1}
		}
		if err := r.spendable(c, id); err != nil {
			return WalletWait{Coin: coinSymbol(id), State: WalletSwapUnsent}
		}
	}
	return WalletWait{}
}

func (r *repairState) setRunning(id uint32, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running == nil {
		r.running = make(map[uint32]bool)
	}
	r.running[id] = on
}

func (r *repairState) isRunning(id uint32) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running[id]
}

// clear forgets a core that stopped.
func (r *repairState) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.repaired, r.failed, r.broken, r.looks = nil, nil, nil, nil
}

// watch looks at the wallets' syncs until done.
func (r *repairState) watch(c repairCore, done <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			on := online(c.WalletState)
			for _, id := range nativeWallets {
				st := c.WalletState(id)
				r.look(id, st, on)
				r.noteUnsent(c, id, st)
			}
		}
	}
}

// noteUnsent adds the matches made while a repaired wallet syncs, as of an order
// whose cancel the server got too late.
func (r *repairState) noteUnsent(c repairCore, id uint32, st *core.WalletState) {
	r.mu.Lock()
	noted, repaired := r.repaired[id]
	synced := r.looks[id].synced >= syncedLooks
	r.mu.Unlock()
	if !repaired || synced || notOpened(st) || st.Synced {
		return
	}
	orders, _, err := c.ActiveOrders()
	if err != nil {
		log.Errorf("Reading the DEX's orders during a repaired wallet's sync: %v", err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, repaired := r.repaired[id]; !repaired {
		return
	}
	for _, m := range unsentSwaps(orders, id) {
		if !slices.Contains(noted, m) {
			noted = append(noted, m)
		}
	}
	r.repaired[id] = noted
}

// look counts one look at a wallet's sync. A closed wallet is not looked at,
// and one found stuck stays so until it moves, online or not.
func (r *repairState) look(id uint32, st *core.WalletState, online bool) {
	if notOpened(st) || st.SyncStatus == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.looks == nil {
		r.looks = make(map[uint32]syncLook)
	}
	l, seen := r.looks[id]
	switch {
	case !seen || st.Synced || st.SyncStatus.Blocks != l.blocks:
		l.blocks, l.n = st.SyncStatus.Blocks, 0
	case l.n < stuckLooks && online: // offline the count waits
		l.n++
	}
	if st.Synced {
		l.synced++
	} else if l.synced < syncedLooks { // later it is a loss of peers, not the scan
		l.synced = 0
	}
	r.looks[id] = l
}

// stuck is whether the wallet's sync stands still, with the computer online.
func (r *repairState) stuck(id uint32, st *core.WalletState, online bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, seen := r.looks[id]
	return seen && l.n >= stuckLooks && !st.Synced && online && st.SyncStatus != nil && st.SyncStatus.Blocks == l.blocks
}

// stillStuck keeps a wallet stuck, at the height it has after a failed repair. One
// that had synced before, its files still in place, stays so.
func (r *repairState) stillStuck(id uint32, st *core.WalletState) {
	if notOpened(st) || st.SyncStatus == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.looks[id]
	l.blocks, l.n = st.SyncStatus.Blocks, stuckLooks
	r.looks[id] = l
}

// listed is state, with one for a coin whose wallet core puts back at the end of
// a repair, so that the menu keeps the coin.
func (r *repairState) listed(state func(uint32) *core.WalletState) func(uint32) *core.WalletState {
	return func(id uint32) *core.WalletState {
		st := state(id)
		if st == nil && r.isRunning(id) {
			return new(core.WalletState)
		}
		return st
	}
}

// waitFor is w, or the wait for the repair of its wallet.
func (r *repairState) waitFor(w WalletWait) WalletWait {
	if id, ok := coinID(w.Coin); ok && r.isRunning(id) {
		return WalletWait{Coin: w.Coin, State: WalletRepairing}
	}
	return w
}
