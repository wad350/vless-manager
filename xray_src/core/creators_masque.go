//go:build xray_masque

package core

import (
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/proxy/masque"
)

func init() {
	ProxyInbounds[serial.GetMessageType((*masque.ServerConfig)(nil))] = inboundCreator(masque.NewServer)
	ProxyOutbounds[serial.GetMessageType((*masque.ClientConfig)(nil))] = outboundCreator(masque.NewClient)
}
