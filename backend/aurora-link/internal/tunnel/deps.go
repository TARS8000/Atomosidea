package tunnel

// 依存を go.mod に載せるための import（実装が使い始めたら消してよい）。
import (
	_ "golang.zx2c4.com/wireguard/conn"
	_ "golang.zx2c4.com/wireguard/device"
	_ "golang.zx2c4.com/wireguard/tun/netstack"
)
