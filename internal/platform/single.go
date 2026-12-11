package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// LockName 是单实例锁文件名（FR-6.7）：数据目录下，与 state.json 同级。
const LockName = "agnes-proxy.lock"

// Peer 是锁文件里记的「另一个实例」的信息。
// InternalSecret 存在这里的用意：二次启动的进程要能证明自己是「本机同一用户」的
// 二次启动，才能请求对方打开面板。seed 文件与锁文件都在数据目录下（ACL 保护），
// 不经过网络、不落日志，面板也从不回显它。
type Peer struct {
	PID            int    `json:"pid"`
	Port           int    `json:"port"`
	InternalSecret string `json:"internal_secret"`
	Started        string `json:"started"`
}

// Lock 是本进程持有的单实例锁。
type Lock struct {
	path string
	// peer 是接管前发现的旧实例信息（被唤醒用），无则零值。
	peer Peer
	// held 表示当前真的拿着锁（stale 被清掉后也持锁）。
	held bool
}

// ErrAlreadyRunning 表示已有活着的实例在跑；调用方应唤醒它然后自己退出（FR-6.7/13.7）。
type ErrAlreadyRunning struct {
	Peer Peer
}

func (e *ErrAlreadyRunning) Error() string {
	return fmt.Sprintf("agnes-proxy 已在运行（pid=%d port=%d）", e.Peer.PID, e.Peer.Port)
}

// Acquire 取单实例锁。返回 *ErrAlreadyRunning 时说明该去唤醒旧实例。
//
// 判断「旧实例还活着吗」不用进程枚举（要 Win32 API，且 PID 会被复用），
// 而是**直接 POST 一下对方的 /wake**：那是我们自己的接口，能应答就是活着。
// 这也顺带覆盖了「对方在启动中还没来得及监听」——那就多试几次（见 retryWake）。
func Acquire(dir string) (*Lock, error) {
	path := filepath.Join(dir, LockName)
	l := &Lock{path: path}

	for attempt := 0; attempt < 2; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			// 抢到锁：先写一份占位（进程信息由 Update 补全）
			_ = json.NewEncoder(f).Encode(Peer{PID: os.Getpid(), Started: time.Now().Format(time.RFC3339)})
			f.Close()
			l.held = true
			return l, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("创建锁文件失败（数据目录不可写？）: %w", err)
		}

		// 锁文件在：读它，判断对方是否活着
		if peer, rerr := readPeer(path); rerr == nil {
			l.peer = peer
			if wakePeer(peer) {
				return nil, &ErrAlreadyRunning{Peer: peer}
			}
		}
		// 对方不应答（崩溃残留、或端口没起）⇒ 清掉陈旧锁重试一次
		os.Remove(path)
	}
	return nil, errors.New("无法获得单实例锁：锁文件反复被抢占")
}

// AcquireWait 是「重启接管」用的获取锁：等旧实例自己退出（它退出时会 Release
// 删掉锁文件），期间反复重试，直到拿到或超时。普通启动绝不该用它——
// 二次双击 exe 必须立刻唤醒已有实例并退出（FR-6.7），而不是傻等。
func AcquireWait(dir string, timeout time.Duration) (*Lock, error) {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		l, err := Acquire(dir)
		if err == nil {
			return l, nil
		}
		var running *ErrAlreadyRunning
		if !errors.As(err, &running) {
			return nil, err // 锁文件写不进去这类硬错误，等下去也不会好
		}
		last = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("等待旧实例退出超时（%s）: %w", timeout, last)
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// Peer 返回接管前发现的旧实例信息。
func (l *Lock) Peer() Peer { return l.peer }

// Update 把「本实例」的端口与内部密钥写进锁文件（监听成功后调用）。
func (l *Lock) Update(port int, secret string) error {
	if l == nil || !l.held {
		return errors.New("未持有实例锁")
	}
	b, err := json.Marshal(Peer{PID: os.Getpid(), Port: port, InternalSecret: secret, Started: time.Now().Format(time.RFC3339)})
	if err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}

// Release 释放锁（优雅退出时调用；不调用则下次启动会走「陈旧锁」分支多一次探测）。
//
// 删除前必须校验锁文件里记的还是**本进程的 PID**：重启交接（FR-11.17）时旧实例
// shutdown 收尾晚于新实例抢锁——新实例发现旧实例已不应答，会删旧锁并写自己的新锁；
// 若旧实例此时无条件 os.Remove，删掉的正是新实例的锁（0.2.54 现场：dist 的锁
// 被交接竞态删空，下次双击 exe 会绕过唤醒直接 bind 撞端口、弹「启动失败」）。
// PID 对不上 = 锁已易主 = 只标记自己放手，绝不动文件。
func (l *Lock) Release() {
	if l == nil || !l.held {
		return
	}
	l.held = false
	if peer, err := readPeer(l.path); err == nil && peer.PID != os.Getpid() {
		return
	}
	os.Remove(l.path)
}

func readPeer(path string) (Peer, error) {
	var p Peer
	b, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, err
	}
	return p, nil
}

// wakePeer 请求旧实例打开面板。任何一步不对都算「对方不在」，交给上层清锁重来。
func wakePeer(p Peer) bool {
	_, err := WakePeer(p)
	return err == nil
}

// WakePeer 请求已在运行的实例签一张带令牌的登录链接（FR-6.7 / FR-13.7）。
//
// 为什么由「第二个进程」去打开浏览器：新进程拿不到旧进程内存里的会话，
// 但它能从锁文件读到端口与内部密钥，于是让旧实例签令牌、新进程负责唤起并退出，
// 结果等价于「双击托盘图标」，且进程数恒为 1（FR-13.7 验收）。
func WakePeer(p Peer) (string, error) {
	if p.Port <= 0 || p.InternalSecret == "" {
		return "", errors.New("锁文件缺少端口或内部密钥")
	}
	target := "http://127.0.0.1:" + strconv.Itoa(p.Port) + "/wake"
	req, err := http.NewRequest(http.MethodPost, target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Internal-Auth", p.InternalSecret)
	cli := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("唤醒被拒：HTTP %d", resp.StatusCode)
	}
	var body struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&body); err != nil {
		return "", err
	}
	if body.URL == "" {
		return "", errors.New("唤醒响应里没有 url")
	}
	return body.URL, nil
}
