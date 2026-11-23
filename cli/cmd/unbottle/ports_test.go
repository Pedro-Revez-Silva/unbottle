package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
)

type portRange struct{ from, to int }

var testPortBlock = portRange{from: 20000, to: 32768}

func (r portRange) holds(port int) bool { return port >= r.from && port < r.to }

func (r portRange) half() int { return (r.to - r.from) / 2 }

func (r portRange) lockFor(port int) int { return port + r.half() }

func parseEphemeralPorts(text string) (portRange, bool) {
	f := strings.Fields(text)
	if len(f) != 2 {
		return portRange{}, false
	}
	lo, err1 := strconv.Atoi(f[0])
	hi, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil || lo <= 0 || hi < lo {
		return portRange{}, false
	}
	return portRange{from: lo, to: hi + 1}, true
}

func systemEphemeralPorts() (portRange, bool) {
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return portRange{}, false
	}
	return parseEphemeralPorts(string(b))
}

func bindablePort(port int) bool {
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

type heldPort struct {
	port int
	lock *net.TCPListener
}

func allocatePort(block portRange, ephemeral *portRange, start int) (heldPort, error) {
	size := block.half()
	attempts := min(200, size)
	tried := 0
	var busy []string
	for i := 0; i < size && tried < attempts; i++ {
		port := block.from + (start+i)%size
		if ephemeral != nil && ephemeral.holds(port) {
			continue
		}
		tried++
		l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(block.lockFor(port))))
		if err != nil {
			continue
		}
		if bindablePort(port) {
			return heldPort{port: port, lock: l.(*net.TCPListener)}, nil
		}
		l.Close()
		busy = append(busy, strconv.Itoa(port))
	}
	if tried == 0 {
		return heldPort{}, fmt.Errorf("no test port block outside the OS ephemeral range %d-%d; set a narrower ip_local_port_range", ephemeral.from, ephemeral.to-1)
	}
	msg := fmt.Sprintf("no free test port after %d candidates in %d-%d, locked through %d-%d", tried, block.from, block.from+size-1, block.from+size, block.from+2*size-1)
	if len(busy) > 0 {
		msg += "; occupied by other processes: " + strings.Join(busy[:min(10, len(busy))], ", ")
	}
	return heldPort{}, errors.New(msg)
}

type reservedPort struct {
	addr string
	lock *os.File
}

func reservePort(t *testing.T) reservedPort {
	t.Helper()
	var ephemeral *portRange
	if r, ok := systemEphemeralPorts(); ok {
		ephemeral = &r
	}
	held, err := allocatePort(testPortBlock, ephemeral, rand.IntN(testPortBlock.half()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.lock.Close() })
	lock, err := held.lock.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	return reservedPort{addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(held.port)), lock: lock}
}

func TestEphemeralPortsAreReadAsTheKernelWritesThem(t *testing.T) {
	for _, c := range []struct {
		text string
		want portRange
		ok   bool
	}{
		{"32768\t60999\n", portRange{32768, 61000}, true},
		{"49152 65535", portRange{49152, 65536}, true},
		{"", portRange{}, false},
		{"60999 32768", portRange{}, false},
		{"0 100", portRange{}, false},
		{"a b", portRange{}, false},
	} {
		if got, ok := parseEphemeralPorts(c.text); got != c.want || ok != c.ok {
			t.Errorf("parseEphemeralPorts(%q) = %v, %v; want %v, %v", c.text, got, ok, c.want, c.ok)
		}
	}
}

func TestTwoAllocationsInOneProcessNeverShareAPort(t *testing.T) {
	start := rand.IntN(testPortBlock.half())
	seen := map[int]bool{}
	for range 5 {
		held, err := allocatePort(testPortBlock, nil, start)
		if err != nil {
			t.Fatal(err)
		}
		defer held.lock.Close()
		if seen[held.port] {
			t.Fatalf("port %d was handed out twice", held.port)
		}
		seen[held.port] = true
	}
}

func browserFixtureLockFor(port int) int { return port + 6384 }

func TestAPortWhoseBrowserFixtureLockIsHeldIsSkipped(t *testing.T) {
	for range 20 {
		start := rand.IntN(testPortBlock.half())
		probe, err := allocatePort(testPortBlock, nil, start)
		if err != nil {
			t.Fatal(err)
		}
		probe.lock.Close()
		candidate := probe.port
		other, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(browserFixtureLockFor(candidate))))
		if err != nil {
			continue
		}
		defer other.Close()
		if !bindablePort(candidate) {
			continue
		}
		held, err := allocatePort(testPortBlock, nil, candidate-testPortBlock.from)
		if err != nil {
			t.Fatal(err)
		}
		defer held.lock.Close()
		if held.port == candidate {
			t.Fatalf("port %d was handed out while the browser fixtures' lock on %d was held", candidate, browserFixtureLockFor(candidate))
		}
		return
	}
	t.Fatal("found no bindable candidate whose browser fixture lock could be held in 20 tries")
}

func TestAPortInsideTheEphemeralRangeIsNeverReturned(t *testing.T) {
	start := rand.IntN(testPortBlock.half() - 100)
	ephemeral := portRange{from: testPortBlock.from + start, to: testPortBlock.from + start + 100}
	held, err := allocatePort(testPortBlock, &ephemeral, start)
	if err != nil {
		t.Fatal(err)
	}
	defer held.lock.Close()
	if ephemeral.holds(held.port) || !testPortBlock.holds(held.port) {
		t.Fatalf("port %d is inside the ephemeral range %v or outside the block", held.port, ephemeral)
	}
	everything := portRange{from: 1024, to: 65536}
	if _, err := allocatePort(testPortBlock, &everything, 0); err == nil || !strings.Contains(err.Error(), "outside the OS ephemeral range") {
		t.Fatalf("a block entirely inside the ephemeral range: %v", err)
	}
}
