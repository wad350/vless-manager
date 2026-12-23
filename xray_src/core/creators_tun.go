//go:build xray_tun

package core

import (
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/proxy/tun"
)

func init() {
	ProxyInbounds[serial.GetMessageType((*tun.Config)(nil))] = inboundCreator(tun.New)
}
