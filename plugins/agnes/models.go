//go:build agnes

// 上游模型清单（FR-15）在插件内的胶水：按站挑优先号、走 transport 的 chat 类
// client 发请求。逻辑都在 internal/models，这里只剩三行接线（原 cmd models.go 原样搬）。
package agnes

import (
	"context"
	"net/http"
	"time"

	"agnesproxy/internal/models"
	"agnesproxy/internal/transport"
)

// modelsTimeout 问一次清单的总预算（原 cmd 常量，20s 留网关抖动余量）。
const modelsTimeout = 20 * time.Second

func (rt *runtime) listModels(fresh bool) []models.Station {
	ctx, cancel := context.WithTimeout(context.Background(), modelsTimeout)
	defer cancel()
	return rt.mag.Get(ctx, models.Targets(rt.kp, rt.pl), rt.doUpstream, fresh)
}

func (rt *runtime) doUpstream(req *http.Request) (*http.Response, error) {
	return rt.cl.Do(req.Context(), transport.Chat, req)
}
