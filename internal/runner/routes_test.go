package runner

import (
	"fmt"
	"testing"
)

func TestRoutes(t *testing.T) {
	linux := linuxRoutes(`Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	0102A8C0	0003	0	0	100	00000000	0	0	0
br-1	4000E70A	00000000	0001	0	0	0	C0FFFFFF	0	0	0
wg0	0000000A	00000000	0001	0	0	0	000000FF	0	0	0
tun0	00000000	0100080A	0003	0	0	0	00000080	0	0	0
tun0	00000080	0100080A	0003	0	0	0	00000080	0	0	0
`)
	if got := fmt.Sprint(linux); got != "[10.231.0.64/26 10.0.0.0/8]" {
		t.Errorf("linux: %s", got)
	}
	darwin := darwinRoutes(`Routing tables

Internet:
Destination        Gateway            Flags               Netif Expire
default            192.168.2.1        UGScg                 en0
0/1                10.8.0.5           UGScg               utun4
10.8/16            10.8.0.5           UGSc                utun4
127                127.0.0.1          UCS                   lo0
128.0/1            10.8.0.5           UGSc                utun4
192.168.2          link#13            UCS                   en0      !
192.168.2.1        84:90:a:ab:38:4c   UHLWIir               en0   1196
192.168.138/23     link#25            UC              bridge100      !
`)
	if got := fmt.Sprint(darwin); got != "[10.8.0.0/16 127.0.0.0/8 192.168.2.0/24 192.168.2.1/32 192.168.138.0/23]" {
		t.Errorf("darwin: %s", got)
	}
}
