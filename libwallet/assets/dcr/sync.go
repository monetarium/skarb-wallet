package dcr

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/monetarium/monetarium-node/addrmgr"
	"github.com/monetarium/monetarium-node/chaincfg"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-wallet/errors"
	"github.com/monetarium/monetarium-wallet/p2p"
	"github.com/monetarium/monetarium-wallet/spv"
	w "github.com/monetarium/monetarium-wallet/wallet"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// reading/writing of properties of this struct are protected by mutex.x
type SyncData struct {
	mu sync.RWMutex

	syncProgressListeners map[string]*sharedW.SyncProgressListener
	showLogs              bool

	synced       bool
	syncing      bool
	syncCtx      context.Context // the sync's; a gap-limit discovery ends with it
	cancelSync   context.CancelFunc
	cancelRescan context.CancelFunc
	syncCanceled chan struct{}
	// A sync that ends by itself starts again. CancelSync clears it, and so
	// decides: a canceled syncer may end with the error of one that lost its peers.
	autoRestart bool
	// Closed by each transaction listener of this sync as it returns, so a
	// cancel can wait for them before the wallet is unloaded.
	txListenersDone []chan struct{}

	bestBlockHeight int32 // Synced peers best block height.

	// Flag to notify syncCanceled callback if the sync was canceled so as to be restarted.
	restartSyncRequested bool

	rescanning          bool
	numOfConnectedPeers int32

	activeSyncData *activeSyncData
}

func (s *SyncData) isSynced() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.synced
}

func (s *SyncData) syncedTo() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bestBlockHeight
}

func (s *SyncData) targetHeight() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.activeSyncData == nil {
		return 0
	}
	return s.activeSyncData.scanStartHeight
}

func (s *SyncData) connectedPeers() int32 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.numOfConnectedPeers
}

func (s *SyncData) generalSyncProgress() *sharedW.GeneralSyncProgress {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.activeSyncData == nil {
		return nil
	}
	return s.activeSyncData.genSyncProgress
}

// reading/writing of properties of this struct are protected by syncData.mu.
type activeSyncData struct {
	syncer    *spv.Syncer
	syncStage utils.SyncStage

	addressDiscoveryCompletedOrCanceled chan bool

	// scanStartTime tracks the time when syncing or rescanning starts.
	scanStartTime time.Time
	// scanStartHeight tracks the height when syncing or rescanning starts.
	scanStartHeight int32

	headersScanTimeSpent   time.Duration // time spent during the headers scan.
	cfiltersScanTimeSpent  time.Duration // time spent during the Cfilters scan.
	addrDiscoveryTimeSpent time.Duration // time spent in address discovery.
	rescanTimeSpent        time.Duration // time spent during the rescan.

	// genSyncProgress tracks progress of the current sync running.
	genSyncProgress *sharedW.GeneralSyncProgress

	totalInactiveDuration time.Duration
	isRescanning          bool
	isAddressDiscovery    bool
}

const (
	InvalidSyncStage          = utils.InvalidSyncStage
	CFiltersFetchSyncStage    = utils.CFiltersFetchSyncStage
	HeadersFetchSyncStage     = utils.HeadersFetchSyncStage
	AddressDiscoverySyncStage = utils.AddressDiscoverySyncStage
	HeadersRescanSyncStage    = utils.HeadersRescanSyncStage
)

func (asset *Asset) IsSyncProgressListenerRegisteredFor(uniqueIdentifier string) bool {
	asset.syncData.mu.RLock()
	_, exists := asset.syncData.syncProgressListeners[uniqueIdentifier]
	asset.syncData.mu.RUnlock()
	return exists
}

func (asset *Asset) AddSyncProgressListener(syncProgressListener *sharedW.SyncProgressListener, uniqueIdentifier string) error {
	if asset.IsSyncProgressListenerRegisteredFor(uniqueIdentifier) {
		return errors.New(utils.ErrListenerAlreadyExist)
	}

	asset.syncData.mu.Lock()
	asset.syncData.syncProgressListeners[uniqueIdentifier] = syncProgressListener
	asset.syncData.mu.Unlock()

	return nil
}

func (asset *Asset) RemoveSyncProgressListener(uniqueIdentifier string) {
	asset.syncData.mu.Lock()
	delete(asset.syncData.syncProgressListeners, uniqueIdentifier)
	asset.syncData.mu.Unlock()
}

func (asset *Asset) syncProgressListeners() []*sharedW.SyncProgressListener {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()

	listeners := make([]*sharedW.SyncProgressListener, 0, len(asset.syncData.syncProgressListeners))
	for _, listener := range asset.syncData.syncProgressListeners {
		listeners = append(listeners, listener)
	}

	return listeners
}

func (asset *Asset) EnableSyncLogs() {
	asset.syncData.mu.Lock()
	asset.syncData.showLogs = true
	asset.syncData.mu.Unlock()
}

func (asset *Asset) SyncInactiveForPeriod(totalInactiveDuration time.Duration) {
	asset.syncData.mu.Lock()
	defer asset.syncData.mu.Unlock()

	if !asset.syncData.syncing || asset.syncData.activeSyncData == nil {
		log.Debug("Not accounting for inactive time, wallet is not syncing.")
		return
	}

	asset.syncData.activeSyncData.totalInactiveDuration += totalInactiveDuration
	if asset.syncData.numOfConnectedPeers == 0 {
		// assume it would take another 60 seconds to reconnect to peers
		asset.syncData.activeSyncData.totalInactiveDuration += secondsToDuration(60.0)
	}
}

func (asset *Asset) SetSpecificPeer(addresses string) {
	asset.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, addresses)
	_ = asset.RestartSpvSync()
}

func (asset *Asset) RemovePeers() {
	asset.SaveUserConfigValue(sharedW.SpvPersistentPeerAddressesConfigKey, "")
	_ = asset.RestartSpvSync()
}

// bootstrapPeerForNet returns hardcoded fallback peers — semicolon-separated,
// the shape ParseWalletPeers expects (wallet_utils.go:323 does
// strings.Split(peerAddresses, ";"), NOT comma) — for the given chain params
// when the user has not configured one and the upstream chaincfg ships with
// empty DNSSeeds. monetarium-node v1.1.0 disables DNSSeeds and tells callers
// to "--addpeer=176.113.164.216:9108", but the live P2P port on the genesis
// node is actually 9508 (verified: the comment in mainnetparams.go is stale).
// Testnet's default port is 19508 (monetarium-node@v1.3.6/chaincfg/
// testnetparams.go:76). Once monetarium-node ships proper DNS seeders, this
// function can return "" and the regular SPV bootstrap path takes over.
//
// Multiple peers per net is intentional: SPV bootstrap is one-shot — if the
// first IP is unreachable (operator drained the box, NAT churn, firewall),
// we'd otherwise refuse to sync at all rather than try the next. Listing
// two adds resilience for the cost of one extra TCP attempt on every
// fresh-wallet startup. Comma-separated DID NOT work — observed in the log
// as `Peering attempt failed: lookup 176.9.28.21:19508,134.249.62.108:19508:
// no such host` (whole string treated as one DNS-resolvable host).
func bootstrapPeerForNet(params *chaincfg.Params) string {
	if len(params.DNSSeeds) > 0 {
		return ""
	}
	switch params.Net {
	case wire.MainNet:
		return "176.113.164.216:9508;62.216.37.206:9508;134.249.62.43:9508;88.99.60.167:9508"
	case wire.TestNet3:
		return "176.9.28.21:19508;134.249.62.108:19508"
	}
	return ""
}

// The pause before a sync that ended by itself starts again. It doubles up to
// the maximum, and a run that lasted the maximum resets it.
const (
	minRestartPause = 5 * time.Second
	maxRestartPause = time.Minute
)

func nextRestartPause(pause, ran time.Duration) time.Duration {
	if pause == 0 || ran >= maxRestartPause {
		return minRestartPause
	}
	return min(2*pause, maxRestartPause)
}

// SpvSync starts the wallet's sync. One that ends by itself, as with the loss
// of its last peer, starts again until CancelSync or a shutdown.
func (asset *Asset) SpvSync() error {
	// A wallet that failed to open has a nil internal *wallet.Wallet, and
	// spv.NewSyncer below dereferences it — the app died with a SIGSEGV
	// instead of reporting the open failure. Since one bad wallet no longer
	// aborts OpenWallets, callers can now reach this with an unopened wallet,
	// so say so rather than crash.
	// Read once: an unload meanwhile would leave a second read with nil.
	dcrWallet := asset.Internal().DCR
	if dcrWallet == nil {
		return utils.ErrDCRNotInitialized
	}

	// prevent an attempt to sync when the previous syncing has not been canceled
	if asset.IsSyncing() || asset.IsSynced() {
		return errors.New(utils.ErrSyncAlreadyInProgress)
	}

	ctx, cancel := asset.ShutdownContextWithCancel()
	syncer, err := asset.newSyncer(ctx, dcrWallet)
	if err != nil {
		cancel()
		return err
	}

	asset.syncData.mu.Lock()
	// A shutdown cancels ctx before it takes this lock to look for a sync to
	// end: it finds this one, or this one finds ctx canceled.
	if ctx.Err() != nil {
		asset.syncData.mu.Unlock()
		cancel()
		return utils.ErrDCRNotInitialized
	}
	// Again, with the lock held: another call may have started a sync since.
	if asset.syncData.syncing || asset.syncData.synced {
		asset.syncData.mu.Unlock()
		cancel()
		return errors.New(utils.ErrSyncAlreadyInProgress)
	}
	asset.waitingForHeaders = true
	asset.syncData.restartSyncRequested = false
	asset.syncData.autoRestart = true
	asset.syncData.begin(ctx, cancel)
	asset.syncData.activeSyncData = newActiveSyncData(syncer)
	asset.syncData.mu.Unlock()

	asset.notifySyncStarted()
	go asset.runSync(ctx, cancel, syncer)
	return nil
}

// begin marks a sync as running, until ctx is canceled. It is called with mu
// held.
func (s *SyncData) begin(ctx context.Context, cancel context.CancelFunc) {
	s.syncing = true
	s.syncCtx = ctx
	s.cancelSync = cancel
	s.syncCanceled = make(chan struct{})
}

// newActiveSyncData holds data used to calculate sync estimates only during sync
func newActiveSyncData(syncer *spv.Syncer) *activeSyncData {
	return &activeSyncData{
		syncer:          syncer,
		syncStage:       InvalidSyncStage,
		scanStartHeight: -1,
	}
}

// newSyncer makes a syncer with the wallet's peers, not running yet.
func (asset *Asset) newSyncer(ctx context.Context, dcrWallet *w.Wallet) (*spv.Syncer, error) {
	peerAddresses := asset.ReadStringConfigValueForKey(sharedW.SpvPersistentPeerAddressesConfigKey, "")
	if peerAddresses == "" {
		if fallback := bootstrapPeerForNet(asset.chainParams); fallback != "" {
			log.Infof("No user peer configured and DNSSeeds empty; using bootstrap peer %s", fallback)
			peerAddresses = fallback
		}
	}
	validPeerAddresses, errs := sharedW.ParseWalletPeers(peerAddresses, asset.chainParams.DefaultPort)
	for _, err := range errs { // Log errors if any
		log.Error(err)
	}

	if len(validPeerAddresses) == 0 && len(errs) > 0 {
		return nil, errors.New(utils.ErrInvalidPeers)
	}

	// Drop a stale peers.json before constructing the addrmgr. The on-disk
	// format moved between dcrd versions; older caches deserialise as
	// "unsupported IP type 0" and the addrmgr starts empty anyway. Removing
	// the file removes an [ERR] line per launch and shaves a couple of
	// seconds off bootstrap when the cache was the only seed.
	if peersJSON := filepath.Join(asset.DataDir(), "peers.json"); peersJSON != "" {
		if err := os.Remove(peersJSON); err != nil && !os.IsNotExist(err) {
			log.Debugf("Could not remove stale peers.json: %v", err)
		}
	}

	addr := &net.TCPAddr{IP: net.ParseIP("::1"), Port: 0}
	addrManager := addrmgr.New(asset.DataDir()) // TODO: be mindful of tor
	lp := p2p.NewLocalPeer(asset.chainParams, addr, addrManager)

	// Set the node to only connect to remote peers whose advertised best block
	// height is greater than the currently synced.
	_, height := dcrWallet.MainChainTip(ctx)
	lp.RequirePeerHeight(height)

	syncer := spv.NewSyncer(dcrWallet, lp)
	syncer.SetNotifications(asset.spvSyncNotificationCallbacks())
	if len(validPeerAddresses) > 0 {
		syncer.SetPersistentPeers(validPeerAddresses)
	}
	return syncer, nil
}

// runSync runs syncer, and after each end that nobody asked for a new one. The
// pause between them is part of the sync: it reads as syncing, and CancelSync
// ends it at once.
func (asset *Asset) runSync(ctx context.Context, cancel context.CancelFunc, syncer *spv.Syncer) {
	var pause time.Duration
	for {
		started := time.Now()
		// syncer.Run uses a wait group to block the thread until the sync context
		// expires or is canceled or some other error occurs such as
		// losing connection to all persistent peers.
		syncError := syncer.Run(ctx)
		cancel() // ends a gap-limit discovery and a rescan with their sync
		// Log every exit reason so diagnosing "sync flips off" reports
		// doesn't depend on stashed UI state. nil here means "errgroup.Wait
		// returned without error" — usually a teardown via NoPeers that
		// swallows the real cause. Keep an INF line so the timeline is
		// reconstructable from the rotated log alone.
		log.Infof("syncer.Run returned for wallet=%s: err=%v", asset.GetWalletName(), syncError)
		// sync has ended or errored
		if syncError != nil {
			if syncError == context.DeadlineExceeded {
				asset.notifySyncError(errors.Errorf("SPV synchronization deadline exceeded: %v", syncError))
			} else if syncError == context.Canceled {
				asset.notifySyncCanceled()
			} else {
				asset.notifySyncError(syncError)
			}
		}

		ran := time.Since(started)
		for {
			// reset sync variables and close the sync's channel
			if ctx, cancel = asset.resetSyncData(); ctx == nil {
				return
			}
			pause = nextRestartPause(pause, ran)
			ran = 0
			log.Infof("[%d] Sync starts again in %s", asset.ID, pause)
			select {
			case <-ctx.Done():
				continue // canceled: the reset ends the sync
			case <-time.After(pause):
			}
			if syncer = asset.nextSyncer(ctx); syncer != nil {
				break
			}
			cancel() // the reset makes a new one
		}
		asset.notifySyncStarted()
	}
}

// nextSyncer makes the syncer of a sync that starts again. It is nil if that
// failed or the sync was canceled meanwhile.
func (asset *Asset) nextSyncer(ctx context.Context) *spv.Syncer {
	// A purchase on the ended sync fails at its next ticket, after at most the
	// VSP's answers for the one before.
	for asset.purchases.Load() > 0 {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
	// CancelSync waits for this sync to end before a shutdown unloads the wallet.
	syncer, err := asset.newSyncer(ctx, asset.Internal().DCR)
	if err != nil {
		log.Errorf("[%d] Starting the sync again: %v", asset.ID, err)
		return nil
	}
	asset.syncData.mu.Lock()
	defer asset.syncData.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	asset.syncData.activeSyncData = newActiveSyncData(syncer)
	return syncer
}

func (asset *Asset) RestartSpvSync() error {
	asset.syncData.mu.Lock()
	asset.syncData.restartSyncRequested = true
	asset.syncData.mu.Unlock()

	asset.CancelSync() // necessary to unset the network backend.
	// The end of a restored wallet's first sync locked it. Synced locked, it
	// would skip its account discovery and still be marked as done, so sync
	// stays off, for the switch to ask for the password again.
	if !asset.ContainsDiscoveredAccounts() && asset.IsLocked() {
		return errors.New(utils.ErrWalletLocked)
	}
	return asset.SpvSync()
}

// CancelSync cancels the running sync, if any, and returns once it has ended.
// With none running it still waits for the tx listeners: a sync that has just
// ended may have left one still reading the wallet.
func (asset *Asset) CancelSync() {
	// Both at once: the sync may end, and another start, while this waits.
	asset.syncData.mu.Lock()
	cancelSync, syncCanceled := asset.syncData.cancelSync, asset.syncData.syncCanceled
	asset.syncData.autoRestart = false
	asset.syncData.mu.Unlock()

	if cancelSync != nil {
		log.Info("Cancelling sync. May take a while for sync to fully cancel.")

		// Stop running cspp mixers
		if asset.IsAccountMixerActive() {
			log.Infof("[%d] Stopping cspp mixer", asset.ID)
			err := asset.StopAccountMixer()
			if err != nil {
				log.Errorf("[%d] Error stopping cspp mixer: %v", asset.ID, err)
			}
		}

		// Cancels the context used for syncer.Run in spvSync().
		// This may not immediately cause the sync process to terminate,
		// but when it eventually terminates, syncer.Run will return `err == context.Canceled`.
		cancelSync()

		// When sync terminates and syncer.Run returns, we will get notified on this channel.
		<-syncCanceled
	}
	asset.waitTxListeners()

	// Indicate that the sync shutdown process is fully complete.
	asset.EndSyncShuttingDown()

	log.Info("Sync fully cancelled.")
}

func (asset *Asset) IsWaiting() bool {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	return asset.waitingForHeaders
}

func (asset *Asset) IsSyncing() bool {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	return asset.syncData.syncing
}

func (asset *Asset) IsConnectedToDecredNetwork() bool {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()
	return asset.syncData.syncing || asset.syncData.synced
}

func (asset *Asset) IsSynced() bool {
	return asset.syncData.isSynced()
}

func (asset *Asset) CurrentSyncStage() utils.SyncStage {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()

	if asset.syncData != nil && asset.syncData.syncing && asset.syncData.activeSyncData != nil {
		return asset.syncData.activeSyncData.syncStage
	}
	return InvalidSyncStage
}

func (asset *Asset) IsAddressDiscovering() bool {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()

	if asset.syncData != nil && asset.syncData.syncing && asset.syncData.activeSyncData != nil {
		return asset.syncData.activeSyncData.isAddressDiscovery
	}

	return false
}

func (asset *Asset) IsSycnRescanning() bool {
	asset.syncData.mu.RLock()
	defer asset.syncData.mu.RUnlock()

	if asset.syncData != nil && asset.syncData.syncing && asset.syncData.activeSyncData != nil {
		return asset.syncData.activeSyncData.isRescanning
	}

	return false
}

func (asset *Asset) ConnectedPeers() int32 {
	return asset.syncData.connectedPeers()
}

func (asset *Asset) GeneralSyncProgress() *sharedW.GeneralSyncProgress {
	if asset.syncData != nil {
		return asset.syncData.generalSyncProgress()
	}
	return nil
}

func (asset *Asset) SyncData() *SyncData {
	return asset.syncData
}

func (asset *Asset) PeerInfoRaw() ([]sharedW.PeerInfo, error) {
	asset.syncData.mu.RLock()
	active := asset.syncData.activeSyncData
	asset.syncData.mu.RUnlock()
	if active == nil { // sync is off, or about to start again
		return nil, errors.New(utils.ErrNotConnected)
	}

	syncer := active.syncer

	infos := make([]sharedW.PeerInfo, 0, len(syncer.GetRemotePeers()))
	for _, rp := range syncer.GetRemotePeers() {
		info := sharedW.PeerInfo{
			ID:             int32(rp.ID()),
			Addr:           rp.RemoteAddr().String(),
			AddrLocal:      rp.LocalAddr().String(),
			Services:       fmt.Sprintf("%08d", uint64(rp.Services())),
			Version:        rp.Pver(),
			SubVer:         rp.UA(),
			StartingHeight: int64(rp.InitialHeight()),
			BanScore:       int32(rp.BanScore()),
		}

		infos = append(infos, info)
	}

	sort.Slice(infos, func(i, j int) bool {
		return infos[i].ID < infos[j].ID
	})

	return infos, nil
}

func (asset *Asset) PeerInfo() (string, error) {
	infos, err := asset.PeerInfoRaw()
	if err != nil {
		return "", err
	}

	result, _ := json.Marshal(infos)
	return string(result), nil
}

func (asset *Asset) GetBestBlock() *sharedW.BlockInfo {
	blockInfo := sharedW.InvalidBlock
	if !asset.WalletOpened() {
		return blockInfo
	}

	walletBestBLock := asset.GetBestBlockHeight()
	if walletBestBLock > sharedW.InvalidBlock.Height {
		blockInfo = &sharedW.BlockInfo{Height: walletBestBLock, Timestamp: asset.GetBestBlockTimeStamp()}
	}

	return blockInfo
}

// GetBestBlockHeight returns the height of the best block already synced.
func (asset *Asset) GetBestBlockHeight() int32 {
	if !asset.WalletOpened() {
		// This method is sometimes called after a wallet is deleted and causes crash.
		log.Error("Attempting to read best block height without a loaded asset.")
		return sharedW.InvalidBlock.Height
	}
	ctx, _ := asset.ShutdownContextWithCancel()
	_, height := asset.Internal().DCR.MainChainTip(ctx)
	return height
}

func (asset *Asset) GetBestBlockTimeStamp() int64 {
	if !asset.WalletOpened() {
		// This method is sometimes called after a wallet is deleted and causes crash.
		log.Error("Attempting to read best block timestamp without a loaded asset.")
		return sharedW.InvalidBlock.Timestamp
	}

	ctx, _ := asset.ShutdownContextWithCancel()
	_, height := asset.Internal().DCR.MainChainTip(ctx)
	identifier := w.NewBlockIdentifierFromHeight(height)
	info, err := asset.Internal().DCR.BlockInfo(ctx, identifier)
	if err != nil {
		log.Error(err)
		return sharedW.InvalidBlock.Timestamp
	}
	return info.Timestamp
}

func (asset *Asset) DiscoverUsage(gapLimit uint32) error {
	if !asset.WalletOpened() {
		return utils.ErrDCRNotInitialized
	}

	netBackend, err := asset.Internal().DCR.NetworkBackend()
	if err != nil {
		return errors.E(utils.ErrNotConnected)
	}

	// rescan from genesis block. Todo: Allow users to supply rescanpoint.
	dcrw := asset.Internal().DCR
	startBlock := dcrw.ChainParams().GenesisHash

	asset.syncData.mu.Lock()
	defer asset.syncData.mu.Unlock()

	// prevent usage discovery if the wallet is syncing.
	if asset.syncData.syncing {
		return errors.New(utils.ErrSyncAlreadyInProgress)
	}

	// Prevent usage discovery if wallet isn't synced.
	if !asset.syncData.synced {
		return errors.New(utils.ErrNotSynced)
	}

	// The sync goes on under the discovery: cancelSync stays the sync's, and
	// cancels both.
	ctx, active := asset.syncData.syncCtx, asset.syncData.activeSyncData
	asset.syncData.syncing = true
	asset.startDiscoveryProgress()

	go func() {
		defer func() {
			asset.syncData.mu.Lock()
			defer asset.syncData.mu.Unlock()
			// Otherwise this sync has ended, and the state may be a later one's.
			if asset.syncData.activeSyncData == active {
				asset.syncData.syncing = false
				active.isAddressDiscovery = false
				active.genSyncProgress = nil
				active.stopDiscoveryProgress()
				active.scanStartTime = time.Time{}
			}
		}()

		err := dcrw.DiscoverActiveAddresses(ctx, netBackend, &startBlock, !dcrw.Locked(), gapLimit)
		if err != nil {
			log.Error(err)
		}
	}()

	return nil
}

// waitTxListeners waits for the transaction listeners of the canceled sync to
// return, so none reads the wallet after it is unloaded. A listener still busy
// after txListenerStopTimeout is logged and left, rather than holding up the
// shutdown.
func (asset *Asset) waitTxListeners() {
	asset.syncData.mu.RLock()
	listeners := slices.Clone(asset.syncData.txListenersDone)
	asset.syncData.mu.RUnlock()
	// Dropped only after the wait: another cancel meanwhile waits for them too.
	defer func() {
		asset.syncData.mu.Lock()
		asset.syncData.txListenersDone = slices.DeleteFunc(asset.syncData.txListenersDone,
			func(done chan struct{}) bool { return slices.Contains(listeners, done) })
		asset.syncData.mu.Unlock()
	}()
	timeout := time.After(txListenerStopTimeout)
	for _, done := range listeners {
		select {
		case <-done:
		case <-timeout:
			log.Warnf("[%d] Transaction listener still busy after %s", asset.ID, txListenerStopTimeout)
			return
		}
	}
}
