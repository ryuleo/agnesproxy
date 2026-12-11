//go:build agnes

package agnes

import (
	"os"
	"path/filepath"
	"testing"

	"agnesproxy/internal/admin"
	"agnesproxy/internal/config"
)

// 复活链回归锁：「清除了密码还是要登录」的后半个根因。
// CLI --set-password（或手改文件）清掉磁盘上的密码后，运行中实例的任何
// 面板写操作都不得把内存里的旧哈希写回 config.json —— 否则下次重启密码复活。
func TestAdoptAuthBreaksHashRevival(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)
	rt.cfg.Auth.Listen = "127.0.0.1"

	// 运行中实例：内存里有个「旧密码」。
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

	// 带外清除：CLI --set-password 直接改磁盘（运行中进程不知情）。
	rt.cfg.Auth.PasswordHash = "stale" // 先污染内存，证明采纳真的发生
	disk := rt.savedAuth
	disk.PasswordHash = ""
	if err := config.Save(dir, config.Config{ConfigVersion: 3, Auth: disk, DataDir: dir}); err != nil {
		t.Fatal(err)
	}

	// 面板做一次无关写操作（如改备注）→ persistConfig。
	if err := rt.persistConfig(); err != nil {
		t.Fatal(err)
	}

	// 磁盘上密码必须仍是清除态，内存会话也必须同步免登录。
	reloaded, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Auth.PasswordHash != "" {
		t.Fatal("面板写操作把已清除的密码哈希写回了 config.json（复活链未断）")
	}
	if rt.sess.HasPassword() {
		t.Fatal("采纳后内存里仍有旧密码：面板会继续要求登录")
	}
}

// 反向：带外把密码改**新**（换密码场景）也要被采纳，而不是被内存旧值覆盖回去。
func TestAdoptAuthPicksUpNewExternalHash(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)
	rt.cfg.Auth.Listen = "127.0.0.1"
	rt.savedAuth = rt.cfg.Auth
	rt.sess = admin.NewSessions()
	if err := config.Save(dir, rt.cfg); err != nil {
		t.Fatal(err)
	}

	newHash, err := admin.HashPassword("new-secret-1")
	if err != nil {
		t.Fatal(err)
	}
	disk := rt.savedAuth
	disk.PasswordHash = newHash
	if err := os.WriteFile(filepath.Join(dir, "config.json"),
		[]byte(`{"config_version":3,"auth":{"require_login":false,"listen":"127.0.0.1","password_hash":"`+newHash+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := rt.persistConfig(); err != nil {
		t.Fatal(err)
	}
	if !rt.sess.HasPassword() {
		t.Fatal("带外设置的新密码未被采纳进内存")
	}
	if !rt.sess.CheckPassword("new-secret-1") {
		t.Fatal("采纳的不是磁盘上的新哈希")
	}
}

// 采纳只碰 password_hash / require_login：磁盘上被改坏的 listen 不许带进运行中
// 进程（否则「暴露且无密码」这个启动期硬约束拦下的不安全态会热进来）。
func TestAdoptAuthIgnoresExternalListen(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)
	rt.cfg.Auth.Listen = "127.0.0.1"
	rt.savedAuth = rt.cfg.Auth
	rt.sess = admin.NewSessions()
	if err := config.Save(dir, rt.cfg); err != nil {
		t.Fatal(err)
	}

	disk := rt.savedAuth
	disk.Listen = "0.0.0.0"
	if err := config.Save(dir, config.Config{ConfigVersion: 3, Auth: disk, DataDir: dir}); err != nil {
		t.Fatal(err)
	}

	if err := rt.persistConfig(); err != nil {
		t.Fatal(err)
	}
	if rt.cfg.Auth.Listen != "127.0.0.1" {
		t.Fatal("带外改的 listen 被热采纳进内存：违背「暴露且无密码拒启」的约束语义")
	}
}
