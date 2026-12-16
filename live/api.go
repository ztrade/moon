package live

import (
	"fmt"
	"strconv"
)

// PlaceManualOrder 发送一笔显式限价手工委托。key 可以是策略 Key 或合约代码。
// offset=OffsetClose 时会按交易所规则自动拆成平今/平昨。
func (e *LiveEngine) PlaceManualOrder(key string, side Side, offset Offset, price float64, qty int, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return fmt.Errorf("未知合约 %q", key)
	}
	if offset == OffsetClose {
		_, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "manual", false, false, nil)
		return err
	}
	_, err := e.submitWithPriceLocked(sym, side, offset, price, qty, reason, "manual", false, nil)
	return err
}

// PlaceProtectiveOrder places a risk close order that bypasses ordinary order
// guards (price deviation and unavailable-close checks). It returns the local
// order IDs so callers can persist broker identifiers immediately.
func (e *LiveEngine) PlaceProtectiveOrder(key string, side Side, offset Offset,
	price float64, qty int, reason string, orderRefBase uint64,
) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return nil, fmt.Errorf("未知合约 %q", key)
	}
	var meta *liveOrderMeta
	if orderRefBase > 0 {
		meta = &liveOrderMeta{orderRef: strconv.FormatUint(orderRefBase, 10)}
	}
	if offset == OffsetClose {
		return e.submitCloseOrderLocked(sym, side, price, qty, reason, "risk", true, false, meta)
	}
	id, err := e.submitWithPriceLocked(sym, side, offset, price, qty, reason, "risk", true, meta)
	if err != nil {
		return nil, err
	}
	return []string{id}, nil
}

// ManualTrade 按对手价发送一笔市价式限价单（买取卖一、卖取买一），并根据
// 当前持仓自动判断开/平。用于盯盘界面的快捷下单。
func (e *LiveEngine) ManualTrade(key string, side Side, qty int, reason string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return fmt.Errorf("未知合约 %q", key)
	}
	if qty <= 0 {
		return fmt.Errorf("数量必须大于 0")
	}
	switch {
	case side == Sell && e.positionQtyLocked(sym, 1) > 0:
		_, err := e.submitCloseOrderLocked(sym, side, 0, qty, reason, "manual", false, true, nil)
		return err
	case side == Buy && e.positionQtyLocked(sym, -1) > 0:
		_, err := e.submitCloseOrderLocked(sym, side, 0, qty, reason, "manual", false, true, nil)
		return err
	}
	px, ok := e.marketablePriceLocked(sym, side)
	if !ok {
		return fmt.Errorf("%s 尚无行情", sym.key)
	}
	_, err := e.submitWithPriceLocked(sym, side, OffsetOpen, px, qty, reason, "manual", false, nil)
	return err
}

// CancelOrder 撤销一笔活动委托。
func (e *LiveEngine) CancelOrder(clientID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.orderIndexLocked(clientID) < 0 {
		return fmt.Errorf("委托 %s 不存在", clientID)
	}
	return e.cancelOrderLocked(clientID)
}

// SetStops 设置/修改某合约的盯盘止损止盈（0 表示取消该项）。与策略
// Context.SetStops 共用同一份本地止损状态，可供图表拖动线调用。
func (e *LiveEngine) SetStops(key string, stop, take float64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return fmt.Errorf("未知合约 %q", key)
	}
	failed := false
	for _, side := range []Side{Sell, Buy} {
		if p := e.pendingExitForSideLocked(sym, side); p != nil {
			if !p.Failed {
				return fmt.Errorf("%s 止损平仓进行中，暂不能修改止损线", sym.key)
			}
			failed = true
		}
	}
	if failed {
		e.clearPendingExitsForSymbolLocked(sym.key)
		e.logLocked("warn", "%s 已清除失败的止损追价状态，请确认残留挂单", sym.key)
	}
	e.setStopsLocked(sym, stop, take)
	return nil
}

// FlattenAll 撤销全部活动委托，并按对手价超价平掉全部持仓。
func (e *LiveEngine) FlattenAll() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancelAllWorkingOrdersLocked()
	e.flattenLocked("手动平仓")
	e.logLocked("warn", "已手动全部平仓")
}
