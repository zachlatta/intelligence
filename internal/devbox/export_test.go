package devbox

// HoldsKey: the box's passphrase is still in memory.
func (p *RobotProvider) HoldsKey(providerID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[providerID] != nil
}

var StillWritingTx = stillWritingTx

// ClearMarket drops the auction listings kept, as a sale does.
func (p *RobotProvider) ClearMarket() { p.invalidateMarketCache() }
