//go:build !android && !ios

package libwallet

import (
	"context"
	"sync"

	"decred.org/dcrdex/client/asset/mon"
	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/dcrutil"
	"github.com/monetarium/monetarium-node/mixing"
	"github.com/monetarium/monetarium-node/txscript/stdaddr"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-wallet/p2p"
	"github.com/monetarium/monetarium-wallet/wallet"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
)

// quitState ends core's VAR block downloads at a quit with no peer. Core does
// not cancel them as it stops: its search for a refund's block would hold the
// quit for 40 seconds.
type quitState struct {
	mu    sync.Mutex // not dexState's, which a stop of core holds
	ctx   context.Context
	end   context.CancelFunc
	peers func() int32 // of the wallet last handed to core
}

// syncer is the sync of w to hand to core.
func (q *quitState) syncer(w *dcr.Asset) mon.HostSyncer {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx == nil {
		q.ctx, q.end = context.WithCancel(context.Background())
	}
	q.peers = w.ConnectedPeers
	return quitSyncer{hostSyncer{w.Internal().DCR}, q.ctx}
}

// endDownloads ends core's VAR block downloads for a shutdown, those to come
// too, unless the wallet has a peer: a redeem or refund under way may need one.
func (mgr *AssetsManager) endDownloads() {
	q := &mgr.dex.quit
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx != nil && q.peers() == 0 {
		q.end()
	}
}

// quitSyncer is a hostSyncer whose block downloads end with quit.
type quitSyncer struct {
	hostSyncer
	quit context.Context
}

func (s quitSyncer) Blocks(ctx context.Context, hashes []*chainhash.Hash) ([]*wire.MsgBlock, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.quit, cancel)()
	return s.hostSyncer.Blocks(ctx, hashes)
}

// The methods below forward to the network backend running at the call.

func (s hostSyncer) Blocks(ctx context.Context, hashes []*chainhash.Hash) ([]*wire.MsgBlock, error) {
	b, err := s.backend()
	if err != nil {
		return nil, err
	}
	return b.Blocks(ctx, hashes)
}

func (s hostSyncer) CFiltersV2(ctx context.Context, hashes []*chainhash.Hash) ([]wallet.FilterProof, error) {
	b, err := s.backend()
	if err != nil {
		return nil, err
	}
	return b.CFiltersV2(ctx, hashes)
}

func (s hostSyncer) PublishTransactions(ctx context.Context, txs ...*wire.MsgTx) error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.PublishTransactions(ctx, txs...)
}

func (s hostSyncer) PublishMixMessages(ctx context.Context, msgs ...mixing.Message) error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.PublishMixMessages(ctx, msgs...)
}

func (s hostSyncer) LoadTxFilter(ctx context.Context, reload bool, addrs []stdaddr.Address, outpoints []wire.OutPoint) error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.LoadTxFilter(ctx, reload, addrs, outpoints)
}

func (s hostSyncer) Rescan(ctx context.Context, blocks []chainhash.Hash, save func(*chainhash.Hash, []*wire.MsgTx) error) error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.Rescan(ctx, blocks, save)
}

func (s hostSyncer) StakeDifficulty(ctx context.Context) (dcrutil.Amount, error) {
	b, err := s.backend()
	if err != nil {
		return 0, err
	}
	return b.StakeDifficulty(ctx)
}

func (s hostSyncer) Synced(ctx context.Context) (bool, int32) {
	b, err := s.backend()
	if err != nil {
		return false, 0
	}
	return b.Synced(ctx)
}

// Done is closed while no backend runs: the DEX sees a disconnected one.
func (s hostSyncer) Done() <-chan struct{} {
	b, err := s.backend()
	if err != nil {
		done := make(chan struct{})
		close(done)
		return done
	}
	return b.Done()
}

func (s hostSyncer) Err() error {
	b, err := s.backend()
	if err != nil {
		return err
	}
	return b.Err()
}

func (s hostSyncer) GetFeeEstimatesByCoinType(ctx context.Context, coinType uint8) (*wallet.FeeEstimates, error) {
	b, err := s.backend()
	if err != nil {
		return nil, err
	}
	return b.GetFeeEstimatesByCoinType(ctx, coinType)
}

// GetRemotePeers lists the running SPV syncer's peers: none with sync off.
func (s hostSyncer) GetRemotePeers() map[string]*p2p.RemotePeer {
	b, err := s.backend()
	if err != nil {
		return nil
	}
	sp, ok := b.(interface {
		GetRemotePeers() map[string]*p2p.RemotePeer
	})
	if !ok {
		return nil
	}
	return sp.GetRemotePeers()
}
