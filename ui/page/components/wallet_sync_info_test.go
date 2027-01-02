package components

import (
	"testing"

	sharedW "github.com/monetarium/skarb-wallet/libwallet/assets/wallet"
)

type syncStub struct {
	sharedW.Asset
	on    bool
	peers int32
}

func (s syncStub) IsConnectedToNetwork() bool { return s.on }
func (s syncStub) ConnectedPeers() int32      { return s.peers }

// TestIsOnline: a sync that goes on with no peer, as in an outage, is offline.
func TestIsOnline(t *testing.T) {
	for _, tc := range []struct {
		on    bool
		peers int32
		want  bool
	}{{false, 0, false}, {false, -1, false}, {false, 1, false}, {true, 0, false}, {true, 1, true}} {
		if got := IsOnline(syncStub{on: tc.on, peers: tc.peers}); got != tc.want {
			t.Errorf("sync on %v, %d peers: online %v, want %v", tc.on, tc.peers, got, tc.want)
		}
	}
}
