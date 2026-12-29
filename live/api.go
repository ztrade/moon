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
	meta := &liveOrderMeta{tag: e.externalOrderTag(), fallbackClose: offset.IsClose()}
	if offset == OffsetClose {
		_, err := e.submitCloseOrderLocked(sym, side, price, qty, reason, "manual", false, false, meta)
		return err
	}
	_, err := e.submitWithPriceLocked(sym, side, offset, price, qty, reason, "manual", false, meta)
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
	if !offset.IsClose() {
		return nil, fmt.Errorf("保护单必须平仓")
	}
	var meta *liveOrderMeta
	if orderRefBase > 0 {
		meta = &liveOrderMeta{orderRef: strconv.FormatUint(orderRefBase, 10), tag: tagAll}
	} else {
		meta = &liveOrderMeta{tag: tagAll}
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
	meta := &liveOrderMeta{tag: e.externalOrderTag()}
	switch {
	case side == Sell && e.positionQtyLocked(sym, 1) > 0:
		meta.fallbackClose = true
		_, err := e.submitCloseOrderLocked(sym, side, 0, qty, reason, "manual", false, true, meta)
		return err
	case side == Buy && e.positionQtyLocked(sym, -1) > 0:
		meta.fallbackClose = true
		_, err := e.submitCloseOrderLocked(sym, side, 0, qty, reason, "manual", false, true, meta)
		return err
	}
	px, ok := e.marketablePriceLocked(sym, side)
	if !ok {
		return fmt.Errorf("%s 尚无行情", sym.key)
	}
	_, err := e.submitWithPriceLocked(sym, side, OffsetOpen, px, qty, reason, "manual", false, meta)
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
	if err := e.clearFailedPendingExitsLocked(sym, "", true); err != nil {
		return err
	}
	e.setStopsLocked(sym, stop, take)
	return nil
}

// SetStopsForTag 只设置某一个归属标签下的止损/止盈，不影响其他标签的
// 持仓与保护价。标签由调用方定义，moon 只负责按标签隔离 lot 与触发平仓。
func (e *LiveEngine) SetStopsForTag(key, tag string, stop, take float64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return fmt.Errorf("未知合约 %q", key)
	}
	if err := e.clearFailedPendingExitsLocked(sym, tag, tag == tagAll); err != nil {
		return err
	}
	e.setStopsForTagLocked(sym, tag, stop, take)
	return nil
}

// PositionTags 返回某合约按归属标签分组的持仓与止损止盈。
func (e *LiveEngine) PositionTags(key string) []PositionTag {
	e.mu.Lock()
	defer e.mu.Unlock()
	sym := e.lookupSymbolLocked(key)
	if sym == nil {
		return nil
	}
	return e.tagPositionSnapshotLocked(sym)
}

// FlattenAll 撤销全部活动委托，并按对手价超价平掉全部持仓。
func (e *LiveEngine) FlattenAll() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cancelAllWorkingOrdersLocked()
	e.flattenLocked("手动平仓")
	e.logLocked("warn", "已手动全部平仓")
}
