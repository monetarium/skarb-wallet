//go:build !android && !ios

package libwallet

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/monetarium/monetarium-node/chaincfg/chainhash"
	"github.com/monetarium/monetarium-node/wire"
	"github.com/monetarium/monetarium-wallet/wallet"

	"github.com/monetarium/skarb-wallet/libwallet/assets/dcr"
	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
	"github.com/monetarium/skarb-wallet/libwallet/utils"
)

// peerlessBackend downloads no block: like the SPV syncer with no peer, it
// waits until the caller gives up.
type peerlessBackend struct {
	wallet.NetworkBackend
	asked chan struct{}
}

func (b peerlessBackend) Blocks(ctx context.Context, _ []*chainhash.Hash) ([]*wire.MsgBlock, error) {
	b.asked <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestQuitEndsDownloads: a quit with no peer ends the block downloads core has
// under way, and each one it asks for as it stops, before it waits for a
// passphrase change, which may wait for one. With a peer they go on.
func TestQuitEndsDownloads(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewAssetsManager(dir, filepath.Join(dir, "logs"), utils.Simulation)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Shutdown)
	a, err := mgr.CreateNewDCRWallet("w", "spending pass", sharedW.PassphraseTypePass, sharedW.WordSeed33)
	if err != nil {
		t.Fatal(err)
	}
	w := a.(*dcr.Asset)
	backend := peerlessBackend{asked: make(chan struct{}, 3)}
	w.Internal().DCR.SetNetworkBackend(backend)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan error, 3)
	// Core keeps the sync it was first handed; a password change hands over another.
	first := mgr.dex.quit.syncer(w)
	download := func() {
		_, err := first.Blocks(ctx, nil)
		ended <- err
	}
	mgr.dex.quit.syncer(w)
	go download()
	go download()
	<-backend.asked
	<-backend.asked

	mgr.dex.quit.peers = func() int32 { return 1 }
	mgr.endDownloads()
	select {
	case err := <-ended:
		t.Fatalf("with a peer, a quit ended a download: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	mgr.dex.quit.syncer(w) // the wallet handed over last counts: no peer
	mgr.passChange.Lock()
	quit := make(chan struct{})
	go func() {
		mgr.Shutdown()
		close(quit)
	}()
	defer func() {
		mgr.passChange.Unlock()
		<-quit
	}()
	for i := range 3 {
		if i == 2 { // the quit has ended the first two
			go download()
		}
		select {
		case err := <-ended:
			if err == nil {
				t.Error("a download ended by the quit gave no error")
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d of 3 downloads ended with the quit", i)
		}
	}
}
