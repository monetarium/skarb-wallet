//go:build android || ios

package libwallet

func (mgr *AssetsManager) TradingMostLots(m *TradingMarket, f OrderForm, side []BookOrder) (MostLots, error) {
	return MostLots{}, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingOrderFees(o NewOrder) (OrderFees, error) {
	return OrderFees{}, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingPlaceOrder(o NewOrder, startupPass string, noMatch func()) (string, error) {
	return "", ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingCancelOrder(id string) error { return ErrTradingNotAvailable }

func (mgr *AssetsManager) TradingOrder(id string) (*TradingOrder, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingOpenOrders() ([]TradingOrder, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingPastOrders() ([]TradingOrder, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) TradingOrderNotes(id string) (OrderNotes, error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) WatchTradingOrderNotes(id string, changed func()) (stop func(), err error) {
	return nil, ErrTradingNotAvailable
}

func (mgr *AssetsManager) OpenTradingOrders() int { return 0 }

func (mgr *AssetsManager) TradingWalletsReady(*TradingMarket) (string, WalletReadiness, error) {
	return "", WalletReady, ErrTradingNotAvailable
}
