//go:build agnes

// 配置导入导出（FR-9.13，原 cmd/agnesproxy/backup.go 原样搬入插件）。
//
// 导出 = 整个 config.json 原样下载（key 已是密文，FR-1.9）。
// 导入分两层：立即生效（key 行集合/三套顺序/备注），保留本机（端口/监听/密码/
// 冷却/定价等设置类字段——远程导入覆盖密码哈希等于把自己锁在门外）。
// 旧格式（kind=agnesproxy-config）明确拒绝并指路。
package agnes

import (
	"encoding/json"
	"errors"
	"fmt"

	"agnesproxy/internal/config"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
)

// exportConfig 导出整个 config.json（key 已是密文，含排序与备注）。
func (rt *runtime) exportConfig() ([]byte, error) {
	return json.MarshalIndent(rt.cfg, "", "  ")
}

// importSummary 是导入结果（面板据此说清「改了什么、要不要重启」）。
type importSummary struct {
	Keys            int  `json:"keys"`
	Disabled        int  `json:"disabled"`
	Notes           int  `json:"notes"`
	OrdersImported  bool `json:"orders_imported"`
	RestartRequired bool `json:"restart_required"`
	StateKept       bool `json:"state_kept"`
}

// importConfig 用导入的 config 覆盖 key/排序/备注（设置保留本机）。
func (rt *runtime) importConfig(raw []byte) (importSummary, error) {
	var sum importSummary
	var probe map[string]any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return sum, fmt.Errorf("不是合法的 JSON：%w", err)
	}
	if k, _ := probe["kind"].(string); k == "agnesproxy-config" {
		return sum, errors.New("这是旧版（≤0.2.24）的配置包：请改为导入 v0.2.25+ 导出的 config.json（旧数据目录可先跑一次 --migrate-v2）")
	}
	var inc config.Config
	if err := json.Unmarshal(raw, &inc); err != nil {
		return sum, fmt.Errorf("不是合法的 config.json：%w", err)
	}
	if inc.ConfigVersion < 3 {
		return sum, errors.New("这份 config.json 没有 config_version（≥3 才内置 key 密文块）——可能是旧版导出的文件")
	}
	if inc.Keys == nil {
		return sum, errors.New("包里没有 key 块，拒绝用空配置覆盖现有配置")
	}
	// 先全量校验再落盘：宁可一条都不改，也不要改进去一半。
	rows, err := inc.Keys.OpenKeysRows()
	if err != nil {
		return sum, fmt.Errorf("包里的 key 密文解不开：%w", err)
	}
	np, perr := keys.ParseRows(rows)
	if perr != nil && np != nil && len(np.Warnings()) > 0 {
		_ = perr // 行级警告不拦导入：与面板逐条添加口径一致，重载时逐行记日志
	} else if perr != nil && len(np.IDs()) == 0 {
		return sum, fmt.Errorf("包里的 key 行集合解析失败：%w", perr)
	}
	for name := range inc.Orders {
		if _, ok := pool.ValidClass(name); !ok {
			return sum, fmt.Errorf("orders 里有未知类别 %q（只认 chat/images/video）", name)
		}
	}

	rt.cfg.Orders = inc.Orders
	rt.cfg.Notes = inc.Notes
	rt.cfg.Keys = inc.Keys
	if err := rt.persistConfig(); err != nil {
		return sum, err
	}

	// 立即生效的三样
	rt.loadKeys()
	if rt.pl != nil && len(inc.Orders) > 0 {
		rt.pl.SetOrders(classOrders(inc.Orders))
	}
	rt.notesMu.Lock()
	rt.notes = map[string]string{}
	for k, v := range inc.Notes {
		rt.notes[k] = v
	}
	rt.notesMu.Unlock()
	if rt.mag != nil {
		rt.mag.Drop()
	}

	for _, k := range np.Keys() {
		if k.Disabled {
			sum.Disabled++
		}
	}
	sum.Keys = len(np.IDs())
	sum.Notes = len(inc.Notes)
	sum.OrdersImported = len(inc.Orders) > 0
	sum.RestartRequired = true
	sum.StateKept = true
	rt.markDirty()
	return sum, nil
}
