//go:build harness && !android && !ios

package libwallet

import "github.com/monetarium/skarb-wallet/libwallet/assets/dcr"

// broadcast sends w's draft, as the confirm dialog does.
func broadcast(w *dcr.Asset, pass string) (string, error) {
	send, err := w.PrepareBroadcast()
	if err != nil {
		return "", err
	}
	return send(pass, "")
}
