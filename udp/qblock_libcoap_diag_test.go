package udp_test

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// describeQLibcoapServer describes why the libcoap server with pid may not
// answer at addr: the state of its process, and the UDP sockets bound to its
// CoAP and DTLS ports with their owners. libcoap binds with SO_REUSEADDR, so
// another libcoap server can bind the same port without an error, and Linux
// then delivers the datagrams to the socket bound last. Datagrams that wait in
// the receive queue of the server's own socket mean that it does not read them.
// It reads /proc, so it knows nothing on systems other than Linux.
func describeQLibcoapServer(addr string, pid int) string {
	if runtime.GOOS != "linux" {
		return "no diagnostics on " + runtime.GOOS
	}
	var b strings.Builder
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	fmt.Fprintf(&b, "libcoap server process %d:\n", pid)
	status, err := os.ReadFile(filepath.Join(proc, "status"))
	if err != nil {
		fmt.Fprintf(&b, "  %v\n", err)
	}
	for _, line := range strings.Split(string(status), "\n") {
		name, _, _ := strings.Cut(line, ":")
		if slices.Contains([]string{"State", "Threads", "voluntary_ctxt_switches", "nonvoluntary_ctxt_switches"}, name) {
			fmt.Fprintf(&b, "  %s\n", line)
		}
	}
	if wchan, errW := os.ReadFile(filepath.Join(proc, "wchan")); errW == nil {
		fmt.Fprintf(&b, "  waits in: %s\n", wchan)
	}
	_, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return b.String() + err.Error()
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return b.String() + err.Error()
	}
	owners := socketOwners()
	for _, table := range []string{"/proc/net/udp", "/proc/net/udp6"} {
		data, errT := os.ReadFile(table)
		if errT != nil {
			fmt.Fprintf(&b, "%v\n", errT)
			continue
		}
		for _, s := range parseUDPSockets(string(data)) {
			if s.port == port || s.port == port+1 {
				fmt.Fprintf(&b, "%s: port %d local %s remote %s receive queue %d bytes, %s dropped, owner %s\n",
					table, s.port, s.local, s.remote, s.receiveQueue, s.drops, strings.Join(owners[s.inode], ", "))
			}
		}
	}
	return b.String()
}

type udpSocket struct {
	port         int
	local        string
	remote       string
	receiveQueue int64
	inode        string
	drops        string
}

// parseUDPSockets parses the content of /proc/net/udp or /proc/net/udp6.
func parseUDPSockets(table string) []udpSocket {
	var sockets []udpSocket
	for _, line := range strings.Split(table, "\n") {
		// sl local rem st tx:rx tr:when retrnsmt uid timeout inode ref pointer drops
		fields := strings.Fields(line)
		if len(fields) < 13 {
			continue
		}
		_, portHex, _ := strings.Cut(fields[1], ":")
		port, err := strconv.ParseInt(portHex, 16, 32)
		if err != nil {
			// The header.
			continue
		}
		_, queueHex, _ := strings.Cut(fields[4], ":")
		queue, err := strconv.ParseInt(queueHex, 16, 64)
		if err != nil {
			continue
		}
		sockets = append(sockets, udpSocket{
			port: int(port), local: socketAddress(fields[1]), remote: socketAddress(fields[2]), receiveQueue: queue, inode: fields[9], drops: fields[12],
		})
	}
	return sockets
}

// socketAddress returns the address and port that field, as in 0100007F:1633,
// contains, or field itself if it is not one. The kernel prints an address as
// 32-bit words in the byte order of the machine.
func socketAddress(field string) string {
	ipHex, portHex, _ := strings.Cut(field, ":")
	ip, err := hex.DecodeString(ipHex)
	if err != nil || (len(ip) != net.IPv4len && len(ip) != net.IPv6len) {
		return field
	}
	for i := 0; i < len(ip); i += 4 {
		binary.NativeEndian.PutUint32(ip[i:], binary.BigEndian.Uint32(ip[i:]))
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return field
	}
	return net.JoinHostPort(net.IP(ip).String(), strconv.FormatUint(port, 10))
}

// socketOwners returns the processes that have a socket open, by its inode. It
// skips the processes it may not inspect.
func socketOwners() map[string][]string {
	owners := make(map[string][]string)
	// The pattern is valid, which is the only error Glob returns.
	fds, _ := filepath.Glob("/proc/[0-9]*/fd/*")
	for _, fd := range fds {
		target, err := os.Readlink(fd)
		if err != nil {
			continue
		}
		inode, ok := strings.CutPrefix(target, "socket:[")
		if !ok {
			continue
		}
		inode = strings.TrimSuffix(inode, "]")
		proc := filepath.Dir(filepath.Dir(fd))
		command, _ := os.ReadFile(filepath.Join(proc, "cmdline"))
		owner := fmt.Sprintf("%s (%s)", filepath.Base(proc), strings.TrimSpace(strings.ReplaceAll(string(command), "\x00", " ")))
		if !slices.Contains(owners[inode], owner) {
			owners[inode] = append(owners[inode], owner)
		}
	}
	return owners
}

func TestDescribeQLibcoapServer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc")
	}
	l, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer l.Close()
	client, err := net.DialUDP("udp4", nil, l.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer client.Close()
	_, err = client.Write([]byte("not read"))
	require.NoError(t, err)

	got := describeQLibcoapServer(l.LocalAddr().String(), os.Getpid())
	require.Contains(t, got, "State:")
	port := l.LocalAddr().(*net.UDPAddr).Port
	require.Regexp(t, fmt.Sprintf(`port %d local 127\.0\.0\.1:%d remote 0\.0\.0\.0:0 receive queue [1-9]\d* bytes, 0 dropped, owner %d \(`,
		port, port, os.Getpid()), got)
}

func TestSocketAddress(t *testing.T) {
	word := func(b ...byte) string { return fmt.Sprintf("%08X", binary.NativeEndian.Uint32(b)) }
	zero := word(0, 0, 0, 0)
	require.Equal(t, "127.0.0.1:5683", socketAddress(word(127, 0, 0, 1)+":1633"))
	require.Equal(t, "[::1]:5684", socketAddress(zero+zero+zero+word(0, 0, 0, 1)+":1634"))
	require.Equal(t, "[::]:0", socketAddress(zero+zero+zero+zero+":0000"))
	require.Equal(t, "local_address", socketAddress("local_address"))
}
