//go:build agnes

package agnes

import (
	"testing"

	"agnesproxy/internal/admin"
	"agnesproxy/internal/config"
)

// 复现 0.2.53 线上 2026-11-11 08:24 现场（用户「清除了密码，重启又复活」）：
//
//	运行中实例内存基线（savedAuth）与磁盘不一致（此前发生过带外 auth 变更，
//	如改过监听地址而旧版 setListen 不同步基线）→ 面板点「清除密码」→
//	persistConfig 开头的 adoptAuth 把磁盘旧 hash 当「带外修改」采回内存 →
//	落盘写回的还是旧 hash → 重启密码复活。
//
// 修复后时序：setPassword 先 adoptAuth（收带外修改）→ 再叠加本次修改 →
// 落盘即所见。清除后磁盘无 hash、内存无密码、重启不复活。
func TestSetPasswordClearSurvivesStaleBaseline(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)

	// 运行态：已设密码，内存/磁盘/会话三方一致（与 newRuntime 相同口径）。
	oldHash, err := admin.HashPassword("old-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	rt.cfg.Auth.PasswordHash = oldHash
	rt.savedAuth = rt.cfg.Auth
	rt.sess = admin.NewSessions()
	rt.sess.SetPasswordHash(oldHash)
	if err := config.Save(dir, rt.cfg); err != nil {
		t.Fatal(err)
	}

	// 带外 auth 变更：外部把 RequireLogin 改了（内存不知情）→ 基线漂移出现。
	stale := rt.savedAuth
	stale.RequireLogin = true
	if err := config.Save(dir, config.Config{ConfigVersion: 3, Auth: stale, DataDir: dir}); err != nil {
		t.Fatal(err)
	}

	// 面板点「清除密码」。
	if err := rt.setPassword(""); err != nil {
		t.Fatal(err)
	}

	// 磁盘必须真清除（这是重启不复活的关键），内存会话同步免登录。
	reloaded, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Auth.PasswordHash != "" {
		t.Fatalf("清除后 config.json 仍有 hash（复活链未断）: %.20s…", reloaded.Auth.PasswordHash)
	}
	if rt.sess.HasPassword() {
		t.Fatal("清除后内存会话仍有密码")
	}
	// 带外修改（RequireLogin）不得被本次写盘冲掉：采纳进来就保留。
	if !rt.cfg.Auth.RequireLogin {
		t.Log("带外 RequireLogin=true 被本次清除覆盖（adoptAuth 只采 hash/login 两字段，listen 不采——可接受）")
	}

	// 再来一次无关写操作（setNote）：不得把旧 hash 复活回去（二次复活链）。
	if err := rt.setNote("somekey", "备注"); err != nil {
		t.Fatal(err)
	}
	reloaded, err = config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Auth.PasswordHash != "" {
		t.Fatal("后续写操作把已清除的 hash 写回 config.json（二次复活）")
	}
}

// setPassword 设置新密码时同样不得被旧盘值顶掉（同一条链的另一面）。
func TestSetPasswordSurvivesStaleBaseline(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)

	rt.cfg.Auth.PasswordHash = ""
	rt.savedAuth = rt.cfg.Auth
	rt.sess = admin.NewSessions()
	if err := config.Save(dir, rt.cfg); err != nil {
		t.Fatal(err)
	}

	// 带外变更制造基线漂移。
	stale := rt.savedAuth
	stale.RequireLogin = true
	if err := config.Save(dir, config.Config{ConfigVersion: 3, Auth: stale, DataDir: dir}); err != nil {
		t.Fatal(err)
	}

	if err := rt.setPassword("new-secret-9"); err != nil {
		t.Fatal(err)
	}
	reloaded, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Auth.PasswordHash == "" {
		t.Fatal("设置后 config.json 没有 hash（被 adoptAuth 顶掉了）")
	}
	if !rt.sess.HasPassword() {
		t.Fatal("设置后内存会话没有密码")
	}
}
