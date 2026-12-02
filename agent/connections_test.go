package main

import (
	"fmt"
	"testing"

	gopsnet "github.com/shirou/gopsutil/v3/net"
)

func conn(pid int32, status, lip string, lport uint32, rip string, rport uint32) gopsnet.ConnectionStat {
	return gopsnet.ConnectionStat{Type: sockStream, Status: status, Pid: pid, Laddr: gopsnet.Addr{IP: lip, Port: lport}, Raddr: gopsnet.Addr{IP: rip, Port: rport}}
}

func TestGroupConnections(t *testing.T) {
	lookups := 0
	nameOf := func(pid int32) string {
		lookups++
		return fmt.Sprintf("proc%d", pid)
	}
	conns := []gopsnet.ConnectionStat{
		conn(10, "ESTABLISHED", "192.168.1.5", 50001, "93.184.216.34", 443),
		conn(10, "ESTABLISHED", "192.168.1.5", 50002, "93.184.216.34", 443),
		conn(10, "ESTABLISHED", "192.168.1.5", 50003, "93.184.216.34", 80),
		conn(11, "ESTABLISHED", "192.168.1.5", 50004, "93.184.216.34", 443),
		conn(12, "ESTABLISHED", "127.0.0.1", 50005, "127.0.0.1", 5432),
		conn(12, "ESTABLISHED", "::1", 50006, "::1", 5432),
		conn(13, "LISTEN", "0.0.0.0", 445, "", 0),
		conn(14, "TIME_WAIT", "192.168.1.5", 50007, "8.8.8.8", 53),
		{Type: 2, Status: "", Pid: 15, Laddr: gopsnet.Addr{IP: "192.168.1.5", Port: 5353}, Raddr: gopsnet.Addr{IP: "8.8.8.8", Port: 53}},
	}
	got := groupConnections(conns, nameOf)
	if len(got) != 3 {
		t.Fatalf("want 3 groups, got %d: %+v", len(got), got)
	}
	if got[0].ProcessName != "proc10" || got[0].RemotePort != 443 || got[0].Count != 2 {
		t.Errorf("busiest group first, want proc10:443 x2, got %+v", got[0])
	}
	if lookups != 2 {
		t.Errorf("want one name lookup per process (2), got %d", lookups)
	}
}

func TestGroupConnectionsCap(t *testing.T) {
	var conns []gopsnet.ConnectionStat
	for i := 0; i < maxConnections+50; i++ {
		conns = append(conns, conn(1, "ESTABLISHED", "10.0.0.1", uint32(40000+i), "10.0.0.2", uint32(1000+i)))
	}
	if got := groupConnections(conns, func(int32) string { return "p" }); len(got) != maxConnections {
		t.Fatalf("want %d, got %d", maxConnections, len(got))
	}
}
