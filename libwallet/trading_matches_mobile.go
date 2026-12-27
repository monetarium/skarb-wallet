//go:build android || ios

package libwallet

// OpenTrades is none: a mobile build has no DEX client.
func (mgr *AssetsManager) OpenTrades() ([]ActiveMatch, int) { return nil, 0 }

func (mgr *AssetsManager) TradingUnloadedCoins() []string { return nil }
