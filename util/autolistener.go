package util

import (
	"net"
	"strconv"
	"strings"
)

// Listen on address, which is "host:port", "host", "port", or "" for any
// host. Without a port, tries defaultPort and then the first free port from
// 1234 on.
func GenListener(address string, defaultPort uint16) (net.Listener, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		if _, perr := strconv.ParseUint(address, 10, 16); perr == nil {
			host, portStr = "", address
		} else {
			host, portStr = strings.Trim(address, "[]"), ""
		}
	}
	if portStr != "" && portStr != "0" {
		if _, err := strconv.ParseUint(portStr, 10, 16); err != nil {
			return nil, err
		}
		return net.Listen("tcp", net.JoinHostPort(host, portStr))
	}

	listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(int(defaultPort))))
	if err == nil {
		return listener, nil
	}

	for port := 1234; port < 10000; port++ {
		listener, err = net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			return listener, nil
		}
	}

	return nil, err
}
