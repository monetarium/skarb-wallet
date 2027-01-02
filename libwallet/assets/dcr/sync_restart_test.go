package dcr

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/monetarium/monetarium-node/cointype"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/p2p"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// testPeer is a simnet peer with no blocks, with which a new wallet syncs at
// once. It can go away and come back.
type testPeer struct {
	addr  string
	mu    sync.Mutex
	gone  bool
	conns []net.Conn
}

// newTestPeer starts a peer and makes it the asset's only one.
func newTestPeer(t *testing.T, asset *Asset) *testPeer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &testPeer{addr: l.Addr().String()}
	t.Cleanup(func() { l.Close(); p.away(true) })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			if p.gone {
				c.Close()
			} else {
				p.conns = append(p.conns, c)
				go serveTestPeer(c)
			}
			p.mu.Unlock()
		}
	}()
	asset.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, p.addr)
	return p
}

func serveTestPeer(c net.Conn) {
	defer c.Close()
	for {
		msg, _, err := wire.ReadMessage(c, p2p.Pver, wire.SimNet)
		if err != nil {
			return
		}
		var replies []wire.Message
		switch msg := msg.(type) {
		case *wire.MsgVersion:
			v, err := wire.NewMsgVersionFromConn(c, 1, 0)
			if err != nil {
				return
			}
			v.ProtocolVersion = int32(p2p.Pver)
			v.Services = wire.SFNodeNetwork
			replies = []wire.Message{v, wire.NewMsgVerAck()}
		case *wire.MsgPing:
			replies = []wire.Message{wire.NewMsgPong(msg.Nonce)}
		case *wire.MsgGetHeaders:
			replies = []wire.Message{wire.NewMsgHeaders()}
		case *wire.MsgGetInitState:
			replies = []wire.Message{wire.NewMsgInitState()}
		}
		for _, r := range replies {
			if wire.WriteMessage(c, r, p2p.Pver, wire.SimNet) != nil {
				return
			}
		}
	}
}

func (p *testPeer) away(gone bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone = gone
	if gone {
		for _, c := range p.conns {
			c.Close()
		}
		p.conns = nil
	}
}

// syncedWithPeer is a wallet synced with its only peer.
func syncedWithPeer(t *testing.T) (*Asset, *testPeer) {
	t.Helper()
	asset, _ := newTestAsset(t, "pass")
	peer := newTestPeer(t, asset)
	startSync(t, asset)
	waitFor(t, "the first sync", asset.IsSynced)
	return asset, peer
}

// pausing is whether the sync has ended by itself and is about to start again.
func pausing(asset *Asset) bool {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	return asset.syncData.syncing && asset.syncData.activeSyncData == nil
}

// staysOff watches that the sync is off for longer than the first pause.
func staysOff(t *testing.T, asset *Asset) {
	t.Helper()
	for end := time.Now().Add(minRestartPause + 2*time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if asset.IsConnectedToNetwork() {
			t.Fatal("the sync started again after it was turned off")
		}
	}
}

// within is how long a cancel may take: less than the pause, for which it does
// not wait.
const within = 4 * time.Second

func quick(t *testing.T, what string, f func()) {
	t.Helper()
	start := time.Now()
	f()
	if took := time.Since(start); took > within {
		t.Errorf("%s took %s, want under the pause", what, took)
	}
}

// TestSyncStartsAgain: a sync that lost its last peer starts again by itself,
// once and again, and reads as on all the while.
func TestSyncStartsAgain(t *testing.T) {
	t.Parallel()
	asset, peer := syncedWithPeer(t)
	var starts, off atomic.Int32
	if err := asset.AddSyncProgressListener(&sharedW.SyncProgressListener{
		OnSyncStarted: func() { starts.Add(1) },
	}, "test"); err != nil {
		t.Fatal(err)
	}
	stop, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				if !asset.IsConnectedToNetwork() {
					off.Add(1)
				}
			}
		}
	}()
	for range 2 {
		peer.away(true)
		waitFor(t, "the pause", func() bool { return pausing(asset) })
		if asset.IsSynced() || asset.ConnectedPeers() != 0 {
			t.Errorf("in the pause: synced %v, %d peers", asset.IsSynced(), asset.ConnectedPeers())
		}
		if _, err := asset.PeerInfoRaw(); err == nil || err.Error() != utils.ErrNotConnected {
			t.Errorf("peers in the pause: %v, want %s", err, utils.ErrNotConnected)
		}
		if err := asset.SpvSync(); err == nil || err.Error() != utils.ErrSyncAlreadyInProgress {
			t.Errorf("a second start in the pause: %v, want %s", err, utils.ErrSyncAlreadyInProgress)
		}
		peer.away(false)
		waitClosed(t, waitSynced(asset), "the sync to start again")
		if n := asset.ConnectedPeers(); n != 1 {
			t.Errorf("synced again with %d peers, want 1", n)
		}
	}
	close(stop)
	<-watched
	if n := starts.Load(); n != 2 {
		t.Errorf("%d starts reported for 2 restarts", n)
	}
	if n := off.Load(); n != 0 {
		t.Errorf("the sync read as off %d times", n)
	}
	asset.syncData.mu.RLock()
	listeners := asset.syncData.txListenersDone
	asset.syncData.mu.RUnlock()
	for _, done := range listeners[:len(listeners)-1] {
		waitClosed(t, done, "an ended run's tx listener")
	}
}

func waitSynced(asset *Asset) <-chan struct{} {
	synced := make(chan struct{})
	go func() {
		defer close(synced)
		for end := time.Now().Add(time.Minute); !asset.IsSynced() && time.Now().Before(end); {
			time.Sleep(5 * time.Millisecond)
		}
	}()
	return synced
}

// TestPeerCountOutOfOrder: the count is of the sync's peers, whatever a peer's
// late report says.
func TestPeerCountOutOfOrder(t *testing.T) {
	asset, _ := syncedWithPeer(t)
	report := asset.spvSyncNotificationCallbacks()
	for _, told := range []int32{0, 2} {
		report.PeerDisconnected(told, "")
		if n := asset.ConnectedPeers(); n != 1 {
			t.Errorf("%d peers after a late report of %d, want 1", n, told)
		}
	}
}

// TestSyncOffStaysOff: a sync turned off stays off, turned off while synced,
// when its syncer may end as one that lost its peers, or in the pause. The
// peer is there all the time after.
func TestSyncOffStaysOff(t *testing.T) {
	t.Parallel()
	for _, inPause := range []bool{false, true} {
		t.Run(map[bool]string{false: "synced", true: "in the pause"}[inPause], func(t *testing.T) {
			t.Parallel()
			asset, peer := syncedWithPeer(t)
			if inPause {
				peer.away(true)
				waitFor(t, "the pause", func() bool { return pausing(asset) })
				peer.away(false)
			}
			quick(t, "a cancel", asset.CancelSync)
			staysOff(t, asset)
			startSync(t, asset)
			waitFor(t, "a sync turned on again", asset.IsSynced)
		})
	}
}

// TestSyncOffAsRunEnds: a cancel between the end of a run and its reset, which
// finds the run's own cancel, leaves sync off.
func TestSyncOffAsRunEnds(t *testing.T) {
	asset, _ := newTestAsset(t, "pass")
	syncRunning(asset)
	asset.syncData.autoRestart = true
	canceled := make(chan struct{})
	asset.syncData.cancelSync = sync.OnceFunc(func() { close(canceled) })
	returned := cancelSync(asset)
	waitClosed(t, canceled, "the cancel")
	if ctx, _ := asset.resetSyncData(); ctx != nil {
		t.Error("a canceled sync starts again")
	}
	waitClosed(t, returned, "CancelSync")
	if asset.IsConnectedToNetwork() {
		t.Error("sync is on after a cancel")
	}
}

// TestShutdownInPause: a wallet unloaded in the pause waits for nothing, and
// its sync does not start again.
func TestShutdownInPause(t *testing.T) {
	t.Parallel()
	asset, peer := syncedWithPeer(t)
	peer.away(true)
	waitFor(t, "the pause", func() bool { return pausing(asset) })
	peer.away(false)
	quick(t, "a shutdown", asset.Shutdown)
	staysOff(t, asset)
}

// TestPeerChangeInPause: new peer settings end the pause and sync at once.
func TestPeerChangeInPause(t *testing.T) {
	t.Parallel()
	asset, peer := syncedWithPeer(t)
	peer.away(true)
	waitFor(t, "the pause", func() bool { return pausing(asset) })
	other := newTestPeer(t, asset)
	quick(t, "new peer settings", func() {
		asset.SetSpecificPeer(other.addr)
		waitFor(t, "the sync with the new peer", asset.IsSynced)
	})
}

// TestRestartTriedAgain: a restart that fails is tried again, after a longer pause.
func TestRestartTriedAgain(t *testing.T) {
	t.Parallel()
	asset, peer := syncedWithPeer(t)
	peer.away(true)
	waitFor(t, "the pause", func() bool { return pausing(asset) })
	peer.away(false)
	asset.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "[") // no address: no syncer
	time.Sleep(minRestartPause + 2*time.Second)
	if !pausing(asset) {
		t.Error("no pause after a restart that failed")
	}
	asset.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, peer.addr)
	time.Sleep(minRestartPause)
	if !pausing(asset) {
		t.Error("the second pause is no longer than the first")
	}
	waitClosed(t, waitSynced(asset), "the next try")
	if !asset.IsSynced() {
		t.Error("a restart that failed was not tried again")
	}
}

// TestRestartWaitsForPurchase: the next sync, which sends every recorded tx,
// waits for a ticket purchase on the ended one to drop what it did not publish,
// also when the user turned sync off and on. A cancel does not wait for it.
func TestRestartWaitsForPurchase(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"by itself", "turned off", "off and on"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			asset, peer := syncedWithPeer(t)
			n := int32(1)
			if how == "by itself" {
				n = 2 // the ticket buyer's and the user's
			}
			asset.purchases.Add(n)
			if how == "off and on" {
				quick(t, "a cancel", asset.CancelSync)
				startSync(t, asset)
			} else {
				peer.away(true)
				waitFor(t, "the pause", func() bool { return pausing(asset) })
				peer.away(false)
			}
			time.Sleep(minRestartPause + 2*time.Second)
			if !asset.IsSyncing() || asset.ConnectedPeers() > 0 {
				t.Errorf("syncing %v with %d peers under a purchase, want it to wait", asset.IsSyncing(), asset.ConnectedPeers())
			}
			if how == "turned off" {
				select {
				case <-cancelSync(asset):
				case <-time.After(within):
					asset.purchases.Add(-n) // for the cleanup
					t.Fatal("a cancel waits for the purchase")
				}
				staysOff(t, asset)
				return
			}
			asset.purchases.Add(-n)
			waitFor(t, "the sync after the purchase", asset.IsSynced)
		})
	}
}

// TestPurchaseCounted: a purchase counts as under way while it publishes, and no
// longer once its sync's end has ended it.
func TestPurchaseCounted(t *testing.T) {
	asset, _ := newSendAsset(t)
	coins(t, asset, cointype.CoinTypeVAR, "1000000000")
	asset.SaveUserConfigValue(sharedW.SpendUnconfirmedConfigKey, true)
	n := &endingBackend{publishing: make(chan struct{}), done: make(chan struct{})}
	asset.Internal().DCR.SetNetworkBackend(n)
	bought := make(chan error, 1)
	go func() {
		_, err := asset.PurchaseTickets(0, 1, "", sendPass, nil)
		bought <- err
	}()
	select {
	case <-n.publishing:
	case err := <-bought:
		t.Fatalf("state not reached: the purchase ended before it published: %v", err)
	}
	if got := asset.purchases.Load(); got != 1 {
		t.Errorf("%d purchases counted while one publishes, want 1", got)
	}
	close(n.done)
	if err := <-bought; err == nil {
		t.Error("a purchase that no peer took is told as done")
	}
	if got := asset.purchases.Load(); got != 0 {
		t.Errorf("%d purchases counted after the last, want 0", got)
	}
}

// TestUndiscoveredStaysOff: a restored wallet's first sync that ends by itself
// leaves sync off. A new one, with the wallet locked by the end, would find no
// accounts.
func TestUndiscoveredStaysOff(t *testing.T) {
	for _, discovered := range []bool{false, true} {
		asset, _ := newTestAsset(t, "pass")
		asset.HasDiscoveredAccounts = discovered
		if err := asset.UnlockWallet("pass"); err != nil {
			t.Fatal(err)
		}
		syncRunning(asset)
		asset.syncData.autoRestart = true
		asset.syncData.cancelSync = func() {}
		ctx, _ := asset.resetSyncData()
		if !asset.IsLocked() {
			t.Error("the wallet is unlocked after its sync's end")
		}
		if on := ctx != nil; on != discovered || asset.IsConnectedToNetwork() != discovered {
			t.Errorf("accounts discovered %v: starts again %v, reads as on %v", discovered, on, asset.IsConnectedToNetwork())
		}
		if asset.ContainsDiscoveredAccounts() != discovered {
			t.Error("the end of a sync changed whether accounts are discovered")
		}
		if ctx != nil { // no runSync here to end the pause for the shutdown
			asset.syncData.autoRestart = false
			asset.resetSyncData()
		}
	}
}

// TestUndiscoveredEndsOff: the same through a real sync. The state is set by hand
// once it has completed: a first sync waits for a lost peer and ends by itself
// only on an error.
func TestUndiscoveredEndsOff(t *testing.T) {
	t.Parallel()
	asset, peer := syncedWithPeer(t)
	asset.syncData.mu.Lock() // taken again before the sync's end reads it
	asset.HasDiscoveredAccounts = false
	asset.syncData.mu.Unlock()
	peer.away(true)
	waitFor(t, "the sync's end", func() bool { return !asset.IsConnectedToNetwork() })
	peer.away(false)
	staysOff(t, asset)
}

// TestRestartPause: the pause doubles up to its limit, and a run that lasted
// starts it over.
func TestRestartPause(t *testing.T) {
	var pause time.Duration
	for i, want := range []time.Duration{5, 10, 20, 40, 60, 60} {
		if pause = nextRestartPause(pause, maxRestartPause-1); pause != want*time.Second {
			t.Errorf("pause %d: %s, want %s", i+1, pause, want*time.Second)
		}
	}
	if pause = nextRestartPause(pause, maxRestartPause); pause != minRestartPause {
		t.Errorf("pause after a run that lasted: %s, want %s", pause, minRestartPause)
	}
}

// TestRescanEndsWithSync: a rescan ends with the sync whose network it uses. It
// would wait for that one's peers for good.
func TestRescanEndsWithSync(t *testing.T) {
	asset, peer := syncedWithPeer(t)
	started, lost, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	asset.SetBlocksRescanProgressListener(&sharedW.BlocksRescanProgressListener{
		OnBlocksRescanStarted: func(int) {
			close(started)
			<-lost
		},
		OnBlocksRescanProgress: func(*sharedW.HeadersRescanProgressReport) {},
		OnBlocksRescanEnded:    func(_ int, err error) { ended <- err },
	})
	if err := asset.RescanBlocks(); err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(func() { close(lost) })
	defer release()
	waitClosed(t, started, "the rescan")
	peer.away(true)
	waitFor(t, "the sync's end", func() bool { return !asset.IsSynced() })
	release()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a rescan went on after its sync, and ended with: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the rescan has not ended")
	}
	waitFor(t, "the rescan's end", func() bool { return !asset.IsRescanning() })
}

// TestSyncEndLocks: a sync that ends and starts again leaves the trading
// account unlocked, as the DEX holds it for its swaps, if the wallet was
// locked. An unlocked wallet is locked with all its accounts, and the
// account's own passphrase opens it again, as the DEX does before each step.
func TestSyncEndLocks(t *testing.T) {
	t.Parallel()
	for _, walletUnlocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("wallet unlocked=%v", walletUnlocked), func(t *testing.T) {
			t.Parallel()
			asset, peer := syncedWithPeer(t)
			ctx := context.Background()
			dcrw := asset.Internal().DCR
			if err := asset.UnlockWallet("pass"); err != nil {
				t.Fatal(err)
			}
			acct, err := dcrw.NextAccount(ctx, "trading")
			if err != nil {
				t.Fatal(err)
			}
			if err := dcrw.SetAccountPassphrase(ctx, acct, []byte("own")); err != nil {
				t.Fatal(err)
			}
			// unlock is the state before a lock: the account open, the wallet too or not.
			unlock := func() {
				t.Helper()
				asset.LockWallet()
				if walletUnlocked {
					if err := asset.UnlockWallet("pass"); err != nil {
						t.Fatal(err)
					}
				}
				if err := dcrw.UnlockAccount(ctx, acct, []byte("own")); err != nil {
					t.Fatal(err)
				}
			}
			check := func(when string) {
				t.Helper()
				open, err := dcrw.AccountUnlocked(ctx, acct)
				if err != nil || open == walletUnlocked || !asset.IsLocked() {
					t.Errorf("%s: account unlocked %v (%v), wallet locked %v", when, open, err, asset.IsLocked())
				}
			}
			unlock()
			peer.away(true)
			waitFor(t, "the pause", func() bool { return pausing(asset) })
			check("after the sync's end")
			unlock()
			peer.away(false)
			waitClosed(t, waitSynced(asset), "the sync to start again")
			check("after the next sync")
		})
	}
}
