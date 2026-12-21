/*
Copyright 2019 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
)

const (
	// ipv6ByteLen is the byte length of an IPv6 address.
	ipv6ByteLen = 16
	// Big Int value of 255.255.255.255
	// Maximum numeric value in hex format of the IPv4-Mapped IPv6 Address
	// according to https://www.rfc-editor.org/rfc/rfc4291.html#section-2.5.5.2
	maxIPv4Int = 0xFFFFFFFFFFFF
)

// GetIPAddress renders the IP address, taking the index, offset and step into
// account, it is IP version agnostic.
func GetIPAddress(entry Pool, index int) (IPAddressStr, error) {
	return GetIPAddressBigIndex(entry, big.NewInt(int64(index)))
}

// GetIPAddressBigIndex renders the IP address like GetIPAddress, for an index
// of any size. An IPv6 pool can have more addresses than an int can index.
func GetIPAddressBigIndex(entry Pool, index *big.Int) (IPAddressStr, error) {
	if entry.Start == nil && entry.Subnet == nil {
		return "", errors.New("either Start or Subnet is required for ipAddress")
	}
	var ip net.IP
	var err error
	var ipNet *net.IPNet
	offset := index

	// If start is given, use it to add the offset.
	if entry.Start != nil {
		var endIP net.IP
		if entry.End != nil {
			endIP = net.ParseIP(string(*entry.End))
		}
		ip, err = addOffsetToIP(net.ParseIP(string(*entry.Start)), endIP, offset)
		if err != nil {
			return "", err
		}

		// Verify that the IP is in the subnet.
		if entry.Subnet != nil {
			_, ipNet, err = net.ParseCIDR(string(*entry.Subnet))
			if err != nil {
				return "", err
			}
			if !ipNet.Contains(ip) {
				return "", errors.New("IP address out of bounds")
			}
		}

		// If it is not given, use the CIDR ip address and increment the offset by 1.
	} else {
		ip, ipNet, err = net.ParseCIDR(string(*entry.Subnet))
		if err != nil {
			return "", err
		}
		offset = new(big.Int).Add(offset, big.NewInt(1))
		ip, err = addOffsetToIP(ip, nil, offset)
		if err != nil {
			return "", err
		}

		// Verify that the ip is in the subnet.
		if !ipNet.Contains(ip) {
			return "", errors.New("IP address out of bounds")
		}
	}
	return IPAddressStr(ip.String()), nil
}

// ValidatePool validates the address-range fields of a single pool entry: that
// any Start/End/Subnet values present are well-formed, and that start <= end
// when both Start and End are set. It is intentionally lenient about presence
// (a Start-only or End-only pool is valid for the sequential strategy), so it
// does not require Start or Subnet to be set and does not bound-check the size.
// It is the shared validation used by both the webhook and GetPoolSize so the
// range/format checks live in a single place.
func ValidatePool(entry Pool) error {
	var startIP, endIP net.IP

	if entry.Start != nil {
		startIP = net.ParseIP(string(*entry.Start))
		if startIP == nil {
			return fmt.Errorf("invalid Start IP %q", *entry.Start)
		}
	}
	if entry.End != nil {
		endIP = net.ParseIP(string(*entry.End))
		if endIP == nil {
			return fmt.Errorf("invalid End IP %q", *entry.End)
		}
	}
	if entry.Subnet != nil {
		if _, _, err := net.ParseCIDR(string(*entry.Subnet)); err != nil {
			return fmt.Errorf("invalid Subnet %q: %w", *entry.Subnet, err)
		}
	}
	if startIP != nil && endIP != nil {
		if new(big.Int).SetBytes(startIP.To16()).Cmp(new(big.Int).SetBytes(endIP.To16())) > 0 {
			return fmt.Errorf("end IP %s is before start IP %s", endIP, startIP)
		}
	}
	return nil
}

// ErrPoolSizeOverflow is returned by GetPoolSize when a pool is well-formed but
// its size cannot be represented as an int (e.g. a very large IPv6 subnet such
// as a /64 or larger). Callers can use errors.Is to tell this apart from a
// pool that simply could not be sized (malformed/undeterminable), and react
// accordingly (e.g. report an overflowed capacity vs. leave counts unknown).
var ErrPoolSizeOverflow = errors.New("pool size exceeds int range")

// GetPoolSize returns the number of indexable IP addresses in the given pool
// entry, matching the index space accepted by GetIPAddress: GetIPAddress(entry, i)
// is valid for i in [0, size) and returns an error for i >= size. Unlike
// ValidatePool, it requires the pool to be bounded (Start with End/Subnet, or
// Subnet only) so that a finite size can be computed.
func GetPoolSize(entry Pool) (int, error) {
	if err := ValidatePool(entry); err != nil {
		return 0, err
	}
	if entry.Start == nil && entry.Subnet == nil {
		return 0, errors.New("either Start or Subnet is required for ipAddress")
	}

	var startIP, endIP net.IP
	inclusiveStart := true

	switch {
	case entry.Start != nil && entry.End != nil:
		startIP = net.ParseIP(string(*entry.Start))
		endIP = net.ParseIP(string(*entry.End))
	case entry.Start != nil && entry.Subnet != nil:
		_, ipNet, err := net.ParseCIDR(string(*entry.Subnet))
		if err != nil {
			return 0, err
		}
		startIP = net.ParseIP(string(*entry.Start))
		endIP = lastIPInSubnet(ipNet)
	case entry.Start != nil:
		return 0, errors.New("pool with Start requires End or Subnet to determine size")
	default:
		ipAddr, ipNet, err := net.ParseCIDR(string(*entry.Subnet))
		if err != nil {
			return 0, err
		}
		// GetIPAddress with Subnet-only maps index 0 to the subnet address as
		// written plus 1. This is not always the network address, for example
		// for 192.168.2.2/30. So count from the address as written, and exclude
		// it, as GetIPAddress does.
		startIP = ipAddr
		endIP = lastIPInSubnet(ipNet)
		inclusiveStart = false
	}

	s := new(big.Int).SetBytes(startIP.To16())
	e := new(big.Int).SetBytes(endIP.To16())
	diff := new(big.Int).Sub(e, s)
	if diff.Sign() < 0 {
		return 0, fmt.Errorf("end IP %s is before start IP %s", endIP, startIP)
	}
	if inclusiveStart {
		diff.Add(diff, big.NewInt(1))
	}
	if !diff.IsInt64() || diff.Int64() > math.MaxInt {
		return 0, ErrPoolSizeOverflow
	}
	return int(diff.Int64()), nil
}

// lastIPInSubnet returns the highest address contained in the given CIDR.
func lastIPInSubnet(n *net.IPNet) net.IP {
	last := make(net.IP, len(n.IP))
	for i := range n.IP {
		last[i] = n.IP[i] | ^n.Mask[i]
	}
	return last
}

// addOffsetToIP computes the value of the IP address with the offset. It is
// IP version agnostic
// Note that if the resulting IP address is in the format ::ffff:xxxx:xxxx then
// ip.String will fail to select the correct type of ip.
func addOffsetToIP(ip, endIP net.IP, offset *big.Int) (net.IP, error) {
	// Detect IPv4 before normalizing to 16-byte form.
	ip4 := ip.To4() != nil
	// Normalize to the 16-byte form so the byte-length and value checks
	// below hold for both ParseIP and ParseCIDR inputs.
	ip = ip.To16()
	if ip == nil {
		return nil, errors.New("invalid IP address")
	}
	// Create big integers.
	IPInt := big.NewInt(0)

	// Transform the ip into an int. (big endian function).
	IPInt = IPInt.SetBytes(ip)

	// add the two integers.
	IPInt = IPInt.Add(IPInt, offset)

	// return the bytes list.
	IPBytes := IPInt.Bytes()

	IPBytesLen := len(IPBytes)

	// Verify that the IPv4 or IPv6 fulfills their constraints.
	if ip4 {
		if IPInt.Cmp(big.NewInt(maxIPv4Int)) > 0 {
			return nil, fmt.Errorf("IP address overflow for : %s", ip.String())
		}
	} else if IPBytesLen > ipv6ByteLen {
		return nil, fmt.Errorf("IP address overflow for : %s", ip.String())
	}

	// transform the end ip into an Int to compare.
	if endIP != nil {
		endIPInt := big.NewInt(0)
		endIPInt = endIPInt.SetBytes(endIP)
		// Computed IP is higher than the end IP.
		if IPInt.Cmp(endIPInt) > 0 {
			return nil, fmt.Errorf("IP address out of bounds for : %s", ip.String())
		}
	}

	// Copy the output back into an ip.
	copy(ip[ipv6ByteLen-IPBytesLen:], IPBytes)
	return ip, nil
}
