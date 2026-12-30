//go:build android || ios

package libwallet

func (mgr *AssetsManager) TradingCoins() []string { return nil }

func (mgr *AssetsManager) TradingRunning() bool { return false }

func (mgr *AssetsManager) TradingCoinWallet(symbol string) (*CoinWallet, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinNextAddress(symbol string) (string, error) {
	return "", ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinSendFee(symbol, address string, atoms uint64, subtract bool) (fee, rate uint64, err error) {
	return 0, 0, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinSend(symbol, address string, atoms uint64, subtract bool, rate uint64, startupPass string) (string, error) {
	return "", ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingUnclearSend(symbol string) (string, error) {
	return "", ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingSendChecked(symbol, txID string) error {
	return ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCoinTxs(symbol string, n int, before string) ([]CoinTx, error) {
	return nil, ErrTradingNotAvailable
}
