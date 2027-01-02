//go:build android || ios

package libwallet

func (mgr *AssetsManager) TradingWalletRepair(symbol string) WalletRepair { return RepairNone }

func (mgr *AssetsManager) RepairTradingWallet(symbol, startupPass string) (bool, error) {
	return false, ErrTradingNotAvailable
}
