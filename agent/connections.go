package main

import (
	"net"
	"sort"

	gopsnet "github.com/shirou/gopsutil/v3/net"
	gopsprocess "github.com/shirou/gopsutil/v3/process"
)

// ConnectionInfo is one group of established TCP connections: the same program talking to the
// same remote address and port. Count says how many sockets that group holds, so a browser
// with twenty connections to one site is one line, not twenty.
type ConnectionInfo struct {
	Protocol    string `json:"protocol"`
	LocalIp     string `json:"localIp"`
	LocalPort   int    `json:"localPort"`
	RemoteIp    string `json:"remoteIp"`
	RemotePort  int    `json:"remotePort"`
	ProcessName string `json:"processName"`
	ProcessId   int    `json:"processId"`
	Count       int    `json:"count"`
}

// maxConnections bounds the upload. A busy server can hold thousands of sockets; the groups
// with the most sockets are kept.
const maxConnections = 300

const sockStream = 1 // SOCK_STREAM on every supported platform

// groupConnections turns a raw socket list into per-program, per-remote groups. Loopback
// traffic (a program talking to itself or to a local service) is left out: it never leaves the
// machine and would drown the list. nameOf resolves a process id to a name and is called once
// per process.
func groupConnections(conns []gopsnet.ConnectionStat, nameOf func(pid int32) string) []ConnectionInfo {
	type key struct {
		pid        int32
		remoteIp   string
		remotePort uint32
	}
	groups := map[key]*ConnectionInfo{}
	names := map[int32]string{}
	for _, c := range conns {
		if c.Type != sockStream || c.Status != "ESTABLISHED" || c.Raddr.IP == "" || c.Raddr.Port == 0 {
			continue
		}
		rip := net.ParseIP(c.Raddr.IP)
		if rip == nil || rip.IsLoopback() || rip.IsUnspecified() {
			continue
		}
		k := key{c.Pid, c.Raddr.IP, c.Raddr.Port}
		if g, ok := groups[k]; ok {
			g.Count++
			continue
		}
		name, seen := names[c.Pid]
		if !seen {
			if c.Pid > 0 {
				name = nameOf(c.Pid)
			}
			names[c.Pid] = name
		}
		groups[k] = &ConnectionInfo{
			Protocol:    "tcp",
			LocalIp:     c.Laddr.IP,
			LocalPort:   int(c.Laddr.Port),
			RemoteIp:    c.Raddr.IP,
			RemotePort:  int(c.Raddr.Port),
			ProcessName: name,
			ProcessId:   int(c.Pid),
			Count:       1,
		}
	}

	out := make([]ConnectionInfo, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].ProcessName != out[j].ProcessName {
			return out[i].ProcessName < out[j].ProcessName
		}
		if out[i].RemoteIp != out[j].RemoteIp {
			return out[i].RemoteIp < out[j].RemoteIp
		}
		return out[i].RemotePort < out[j].RemotePort
	})
	if len(out) > maxConnections {
		out = out[:maxConnections]
	}
	return out
}

func processName(pid int32) string {
	p, err := gopsprocess.NewProcess(pid)
	if err != nil {
		return ""
	}
	name, err := p.Name()
	if err != nil {
		return ""
	}
	return name
}
