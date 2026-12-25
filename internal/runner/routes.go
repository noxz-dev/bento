package runner

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/bits"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
)

func hostRoutes(ctx context.Context) ([]netip.Prefix, error) {
	switch runtime.GOOS {
	case "linux":
		raw, err := os.ReadFile("/proc/net/route")
		if err != nil {
			return nil, err
		}
		return linuxRoutes(string(raw)), nil
	case "darwin":
		raw, err := exec.CommandContext(ctx, "/usr/sbin/netstat", "-rn", "-f", "inet").Output()
		if err != nil {
			return nil, fmt.Errorf("netstat: %w", err)
		}
		return darwinRoutes(string(raw)), nil
	}
	return nil, fmt.Errorf("a runner does not run on %s", runtime.GOOS)
}

// linuxRoutes reads /proc/net/route, where addresses are hexadecimal in the
// byte order of the machine, which is little endian on all we build for.
func linuxRoutes(table string) (out []netip.Prefix) {
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		dest, err1 := hex.DecodeString(f[1])
		mask, err2 := hex.DecodeString(f[7])
		if err1 != nil || err2 != nil || len(dest) != 4 || len(mask) != 4 {
			continue // the heading
		}
		n := bits.LeadingZeros32(^binary.LittleEndian.Uint32(mask))
		if n > 1 { // a VPN splits the default route into 0/1 and 128/1
			out = append(out, netip.PrefixFrom(netip.AddrFrom4([4]byte{dest[3], dest[2], dest[1], dest[0]}), n).Masked())
		}
	}
	return out
}

// darwinRoutes reads the first column of netstat, which leaves out trailing
// zero bytes and the length that follows from the bytes: 10.8/16, 192.168.2.
func darwinRoutes(table string) (out []netip.Prefix) {
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		dest, length, _ := strings.Cut(f[0], "/")
		n := strings.Count(dest, ".") + 1
		if n > 4 {
			continue
		}
		bits := 8 * n
		if length != "" {
			var err error
			if bits, err = strconv.Atoi(length); err != nil {
				continue
			}
		}
		a, err := netip.ParseAddr(dest + strings.Repeat(".0", 4-n))
		if err != nil || bits <= 1 {
			continue
		}
		if p, err := a.Prefix(bits); err == nil {
			out = append(out, p)
		}
	}
	return out
}
