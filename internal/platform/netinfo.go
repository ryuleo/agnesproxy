package platform

import (
	"net"
	"strings"
)

// LocalIP 猜本机在局域网里的地址（形如 192.168.1.5；猜不到返回 ""）。
//
// 手法是「UDP 连一个外网地址，读内核选出来的本地地址」：UDP 不握手，
// 这个 Dial 不会真的发出任何数据包（离线也不会失败在网络上，
// 只会在没有可用路由时返回错误）。之所以不用枚举网卡：网卡里常有
// 若干 docker/vbox/Hyper-V 虚拟网段，挑第一个往往是错的，
// 而内核的路由选择恰好就是「手机那头能不能连上」的同一套判据。
func LocalIP() string {
	c, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer c.Close()
	addr, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil {
		return ""
	}
	ip := addr.IP.String()
	if ip == "127.0.0.1" || strings.HasPrefix(ip, "127.") {
		return ""
	}
	return ip
}
