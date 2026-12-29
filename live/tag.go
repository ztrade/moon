package live

import "strings"

// 归属标签（tag）是不透明字符串。moon 不解释标签含义，只按标签隔离
// 持仓 lot 的止损/止盈与平仓归属；具体业务含义由调用方决定。

func (e *LiveEngine) defaultOrderTag() string {
	return strings.TrimSpace(e.cfg.DefaultTag)
}

func (e *LiveEngine) externalOrderTag() string {
	return strings.TrimSpace(e.cfg.ExternalTag)
}

func (e *LiveEngine) tagLevelsFor(sym *liveSymbol, tag string) liveLevels {
	if sym == nil {
		return liveLevels{}
	}
	if sym.tagLevels != nil {
		if lv, ok := sym.tagLevels[tag]; ok {
			return lv
		}
	}
	if tag == "" {
		return sym.levels
	}
	return liveLevels{}
}

func (e *LiveEngine) setTagLevelsLocked(sym *liveSymbol, tag string, lv liveLevels) {
	if sym == nil {
		return
	}
	if sym.tagLevels == nil {
		sym.tagLevels = make(map[string]liveLevels)
	}
	sym.tagLevels[tag] = lv
	if tag == "" {
		sym.levels = lv
	}
}

func (e *LiveEngine) clearTagLevelsLocked(sym *liveSymbol, tag string) {
	if sym == nil || sym.tagLevels == nil {
		return
	}
	delete(sym.tagLevels, tag)
	if tag == "" {
		sym.levels = liveLevels{}
	}
}

func (e *LiveEngine) clearAllLevelsLocked(sym *liveSymbol) {
	if sym == nil {
		return
	}
	sym.levels = liveLevels{}
	sym.tagLevels = nil
}

// displayLevelsLocked picks the level pair exposed on BrokerPosition and chart
// snapshots. Prefer the external/manual bucket when it has positions, then the
// default/strategy bucket, then any stored tag levels.
func (e *LiveEngine) displayLevelsLocked(sym *liveSymbol) liveLevels {
	if sym == nil {
		return liveLevels{}
	}
	hasLots := func(tag string) bool {
		return sym.book.lotsByTag(1, tag)+sym.book.lotsByTag(-1, tag) > 1e-9
	}
	candidates := []string{e.externalOrderTag(), e.defaultOrderTag(), ""}
	for _, tag := range candidates {
		if !hasLots(tag) {
			continue
		}
		if lv := e.tagLevelsFor(sym, tag); lv.Stop > 0 || lv.Take > 0 {
			return lv
		}
	}
	for _, tag := range candidates {
		if lv := e.tagLevelsFor(sym, tag); lv.Stop > 0 || lv.Take > 0 {
			return lv
		}
	}
	return sym.levels
}

func (e *LiveEngine) tagPositionSnapshotLocked(sym *liveSymbol) []PositionTag {
	seen := make(map[string]bool)
	var tags []string
	add := func(tag string) {
		if !seen[tag] {
			seen[tag] = true
			tags = append(tags, tag)
		}
	}
	for _, dir := range []int{1, -1} {
		s := sym.book.slice(dir)
		for _, l := range *s {
			if l.lots > 1e-9 {
				add(l.tag)
			}
		}
	}
	for tag := range sym.tagLevels {
		add(tag)
	}
	if len(tags) == 0 {
		add("")
	}
	out := make([]PositionTag, 0, len(tags))
	for _, tag := range tags {
		lv := e.tagLevelsFor(sym, tag)
		longQty := int(sym.book.lotsByTag(1, tag) + 1e-9)
		shortQty := int(sym.book.lotsByTag(-1, tag) + 1e-9)
		if longQty == 0 && shortQty == 0 && lv.Stop <= 0 && lv.Take <= 0 {
			continue
		}
		out = append(out, PositionTag{
			Key: sym.key, Symbol: sym.contract, Tag: tag,
			LongQty: longQty, ShortQty: shortQty,
			LongAvg: sym.book.avgPxByTag(1, tag), ShortAvg: sym.book.avgPxByTag(-1, tag),
			StopPrice: lv.Stop, TakePrice: lv.Take,
		})
	}
	return out
}

func (e *LiveEngine) allTagPositionsLocked() []PositionTag {
	var out []PositionTag
	for _, code := range e.codes {
		if sym := e.symbols[code]; sym != nil {
			out = append(out, e.tagPositionSnapshotLocked(sym)...)
		}
	}
	return out
}

func (e *LiveEngine) cleanupClosedLotTagsLocked(sym *liveSymbol, taken []lot) {
	if sym == nil || len(taken) == 0 {
		return
	}
	seen := make(map[string]bool)
	for _, l := range taken {
		if seen[l.tag] {
			continue
		}
		seen[l.tag] = true
		if sym.book.lotsByTag(1, l.tag)+sym.book.lotsByTag(-1, l.tag) <= 1e-9 {
			e.clearTagLevelsLocked(sym, l.tag)
		}
	}
}

func (e *LiveEngine) orderMetaForIDLocked(orderID string) *liveOrderMeta {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return nil
	}
	if meta := e.orderMeta[orderID]; meta != nil {
		return meta
	}
	if o, ok := e.findOrderLocked(orderID); ok && o.ID != orderID {
		return e.orderMeta[o.ID]
	}
	return nil
}

func (e *LiveEngine) fillTagLocked(f Fill, meta *liveOrderMeta) string {
	if meta != nil {
		return meta.tag
	}
	source := strings.TrimSpace(f.StrategyID)
	switch {
	case source == "" || strings.EqualFold(source, "manual"):
		return e.externalOrderTag()
	case strings.EqualFold(source, e.strategyID):
		return e.defaultOrderTag()
	default:
		return e.externalOrderTag()
	}
}
