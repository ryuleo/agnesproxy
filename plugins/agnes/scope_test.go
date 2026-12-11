//go:build agnes

package agnes

import (
	"testing"

	"agnesproxy/internal/config"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
)

// 停用的 key 必须继续在三套顺序里占着位置（FR-3.13）。
//
// 现场：a、b 启用，c 被停用。用户把 c 排在 chat 列表第一位。
// 如果启动时的「顺序基准集合」只认启用的 key，c 会在读排序时被丢掉，
// 等用户哪天把 c 重新启用，它已经悄悄挪到末尾了 —— 这是最难查的那种漂移，
// 所以在这里用真实的启动路径（newApp）锁住，而不是只测 pool 的纯函数。
// v0.2.25 起 key 与排序都住在 config.json（FR-1.9），不再有 key.txt/priority.json。
func TestStartupKeepsDisabledKeyInOrder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGNES_PROXY_DATA", dir)
	t.Setenv("AGNES_API_KEY", "")

	idA := keys.IDOf("sk-AAAA1111")
	idB := keys.IDOf("sk-BBBB2222")
	idC := keys.IDOf("sk-CCCC3333")

	rows := "sk-AAAA1111@https://apihub.agnes-ai.cn\n" +
		"sk-BBBB2222@https://apihub.agnes-ai.cn\n" +
		"# sk-CCCC3333@https://apihub.agnes-ai.cn\n"
	blob, err := config.SealKeysRows([]byte(rows))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Keys = blob
	// chat：停用的 c 排第一；video：只排了两把启用的，c 应接在末尾而不是消失。
	cfg.Orders = map[string][]string{
		"chat":  {idC, idA, idB},
		"video": {idB, idA},
	}
	if err := config.Save(dir, cfg); err != nil {
		t.Fatal(err)
	}

	rt, err := newRuntime(nil, dir, "test")
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}

	if got := rt.pl.Order(pool.ClassChat); len(got) != 3 || got[0] != idC {
		t.Fatalf("chat 顺序应保留停用的 key 在第一位，实际 %v", got)
	}
	if got := rt.pl.Order(pool.ClassVideo); len(got) != 3 || got[0] != idB || got[1] != idA {
		t.Fatalf("video 顺序应保持 b、a 并把停用的 c 接末尾，实际 %v", got)
	}
	// 停用的 key 绝不能参与选号。
	if got := rt.pl.Pick(pool.EPChat, ""); got == nil || got.ID == idC {
		t.Fatalf("停用的 key 不该被选中，实际 %v", got)
	}
}
