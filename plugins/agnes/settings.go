//go:build agnes

// 面板设置类动作（监听/密码）：原 cmd/agnesproxy/app.go 同名方法原样搬。
// 这两个动作操作的是宿主级 auth 段（listen/password_hash），落盘仍走插件统一的
// persistConfig 出口（含带外采纳），语义与拆壳前一致。
package agnes

import (
	"errors"
	"log"

	"agnesproxy/internal/admin"
)

// logf 是测试环境的日志兜底。
func logf(format string, args ...any) { log.Printf("[agnes] "+format, args...) }

// exposed 报「本次运行是否把面板摆到了本机之外」。
func (rt *runtime) exposed() bool { return rt.cfg.Auth.Exposed() }

// setPortHook 由壳注入：把监听端口写进壳级 config.json（端口是壳的 bind 职责）。
var setPortHook func(port int) error

// setPort 改监听端口（v1.64 面板入口）。先由壳落盘（含试绑校验，坏端口当场拒收），
// 再把同一个值同步进插件 config —— 面板导出配置时看到的 port 与实际生效值一致。
// 不热切换：面板提示重启，子进程重启时直接读 config.json 里的新端口。
func (rt *runtime) setPort(port int) error {
	if port < 1 || port > 65535 {
		return errors.New("端口需在 1–65535 之间")
	}
	if setPortHook == nil {
		return errors.New("宿主未注入端口设置能力（测试环境）")
	}
	if err := setPortHook(port); err != nil {
		return err
	}
	rt.cfg.Port = port
	if err := rt.persistConfig(); err != nil {
		// 壳只做了试绑校验，落盘是这里唯一的一次；失败必须让面板看见，
		// 否则用户以为改成了，重启仍在旧端口。
		return err
	}
	return nil
}

// setListen 把新监听地址写进 config.json（不重启生效；面板会提示「需要重启」）。// 与 setPassword 同一条时序红线：先采纳带外修改，再叠加本次修改（否则
// adoptAuth 会把磁盘旧 listen 顶回来——0.2.53 线上清除密码复活就是这条链）。
func (rt *runtime) setListen(addr string) error {
	norm, err := admin.NormalizeListen(addr)
	if err != nil {
		return err
	}
	rt.adoptAuth() // 先收带外修改，防本次写盘被旧盘值覆盖
	if norm != "127.0.0.1" && rt.cfg.Auth.PasswordHash == "" {
		return errors.New("监听非本机地址前必须先设管理密码")
	}
	rt.cfg.Auth.Listen = norm
	rt.savedAuth.Listen = norm // 本次修改直接进基线：写盘后磁盘==基线，别留给下次 adoptAuth 当「带外变更」
	return rt.persistConfig()
}

// setPassword 落盘管理密码（空串 = 清除），先存盘再改内存。
//
// 时序红线（0.2.54 修「清除了重启又复活」）：persistConfig 开头的 adoptAuth
// 会把磁盘 auth 段当「带外修改」采进内存——若先改内存再落盘，本次写入的
// 新值会被 adoptAuth 用磁盘旧值顶掉，落盘写回的还是旧 hash；且落盘后
// savedAuth 记成已清、磁盘却是旧 hash，从此每次落盘都复活。所以必须
// **先采纳带外修改（此时内存还是旧值，基线一致不触发覆盖）→ 再叠加本次
// 修改 → 最后 persistConfig（基线已同步，写盘即所见）**。
func (rt *runtime) setPassword(pw string) error {
	var hash string
	if pw != "" {
		if err := admin.ValidatePasswordPolicy(pw); err != nil {
			return err
		}
		h, err := admin.HashPassword(pw)
		if err != nil {
			return err
		}
		hash = h
	}
	if hash == "" && rt.cfg.Auth.Exposed() {
		return errors.New("面板已暴露到局域网，不能清除密码")
	}
	rt.adoptAuth() // 带外修改（手改 config.json）先收进来，别让本次写盘被旧盘值覆盖
	rt.cfg.Auth.PasswordHash = hash
	if err := rt.persistConfig(); err != nil {
		return err
	}
	rt.savedAuth.PasswordHash = hash
	rt.sess.SetPasswordHash(hash)
	pluginAudit(rt, "设置/清除管理密码完成")
	return nil
}

// pluginAudit 是包内小工具：走宿主 Audit（有则），否则 log（测试环境）。
func pluginAudit(rt *runtime, msg string) {
	if rt.h != nil {
		rt.h.Audit(msg)
		return
	}
	logf(msg)
}
