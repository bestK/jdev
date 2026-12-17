package main

import (
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DetectPhysicalLANIP returns the preferred physical LAN IPv4 for Nacos registration across
// Windows, macOS, and Linux, skipping Clash/Surge/FlClash TUN (198.18.0.0/15), utun/awdl/docker/wsl,
// loopback, and link-local interfaces.
func DetectPhysicalLANIP() string {
	if envIP := strings.TrimSpace(os.Getenv("NACOS_IP")); envIP != "" {
		return envIP
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	type candidate struct {
		ip    string
		score int
	}
	virtualPrefixes := []string{
		"utun", "awdl", "llw", "anpi", "gif", "stf", "bridge", "ap", // macOS virtual / tunnel / AirDrop
		"tun", "tap", "docker", "br-", "veth", "virbr", "cni", "flannel", "wg", "zt", // Linux virtual / container / VPN
		"lo",
	}
	virtualContains := []string{
		"clash", "flclash", "surge", "meta", "wintun", "wireguard", "tailscale",
		"zerotier", "vethernet", "wsl", "hyper-v", "vmware", "virtualbox", "loopback",
	}

	var list []candidate
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		lowerName := strings.ToLower(iface.Name)
		isVirtual := false
		for _, pfx := range virtualPrefixes {
			if strings.HasPrefix(lowerName, pfx) {
				isVirtual = true
				break
			}
		}
		if !isVirtual {
			for _, tok := range virtualContains {
				if strings.Contains(lowerName, tok) {
					isVirtual = true
					break
				}
			}
		}
		if isVirtual {
			continue
		}

		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			// Skip Clash / Surge / FlClash TUN fake-IP range 198.18.0.0/15
			if ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19) {
				continue
			}
			score := 10
			switch {
			case strings.Contains(lowerName, "以太网") || strings.Contains(lowerName, "ethernet") ||
				strings.HasPrefix(lowerName, "eth") || strings.HasPrefix(lowerName, "enp") ||
				strings.HasPrefix(lowerName, "eno") || strings.HasPrefix(lowerName, "ens"):
				score += 20
			case lowerName == "en0": // macOS primary Ethernet / Wi-Fi
				score += 20
			case strings.HasPrefix(lowerName, "en"): // macOS secondary physical NIC (en1, en2...)
				score += 15
			case strings.Contains(lowerName, "wlan") || strings.Contains(lowerName, "wi-fi") || strings.HasPrefix(lowerName, "wlp"):
				score += 12
			}
			if ip4[0] == 192 && ip4[1] == 168 {
				score += 5
			} else if ip4[0] == 10 {
				score += 4
			} else if ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31 {
				score += 3
			}
			list = append(list, candidate{ip: ip4.String(), score: score})
		}
	}
	if len(list) == 0 {
		return ""
	}
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].score > list[j].score
	})
	return list[0].ip
}

// parsePSTimeToNanos parses `ps -o time=` output across macOS ("M:SS.cc" / "MMM:SS.cc")
// and POSIX/Linux ("[DD-]HH:MM:SS" / "MM:SS") into CPU nanoseconds.
func parsePSTimeToNanos(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	var days int64
	if dash := strings.IndexByte(s, '-'); dash > 0 {
		d, err := strconv.ParseInt(s[:dash], 10, 64)
		if err != nil || d < 0 {
			return 0, false
		}
		days = d
		s = s[dash+1:]
	}

	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}

	var hours, mins int64
	var secPart string
	if len(parts) == 3 {
		h, err1 := strconv.ParseInt(parts[0], 10, 64)
		m, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil || h < 0 || m < 0 {
			return 0, false
		}
		hours = h
		mins = m
		secPart = parts[2]
	} else {
		m, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || m < 0 {
			return 0, false
		}
		mins = m
		secPart = parts[1]
	}

	var secs int64
	var fracNanos int64
	if dot := strings.IndexByte(secPart, '.'); dot >= 0 {
		secInt, err := strconv.ParseInt(secPart[:dot], 10, 64)
		if err != nil || secInt < 0 {
			return 0, false
		}
		secs = secInt
		fracStr := secPart[dot+1:]
		if len(fracStr) > 9 {
			fracStr = fracStr[:9]
		}
		for len(fracStr) < 9 {
			fracStr += "0"
		}
		fn, err := strconv.ParseInt(fracStr, 10, 64)
		if err != nil || fn < 0 {
			return 0, false
		}
		fracNanos = fn
	} else {
		secInt, err := strconv.ParseInt(secPart, 10, 64)
		if err != nil || secInt < 0 {
			return 0, false
		}
		secs = secInt
	}

	totalSecs := ((days*24+hours)*60+mins)*60 + secs
	return totalSecs*int64(time.Second) + fracNanos, true
}
