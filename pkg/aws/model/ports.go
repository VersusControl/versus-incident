package model

import (
	"strconv"
	"strings"
)

// PortRule is one entry of a security group or a network ACL. A security
// group entry always allows; a network ACL entry allows or denies and is
// evaluated in Number order. Exactly one of CIDR, PrefixList and Group
// names the other end. Protocol is "tcp", "udp", "icmp", "icmpv6", "all"
// or an IP protocol number; FromPort and ToPort are -1 when the protocol
// has no ports.
type PortRule struct {
	Egress     bool   `json:"egress,omitempty"`
	Protocol   string `json:"protocol"`
	FromPort   int    `json:"from_port"`
	ToPort     int    `json:"to_port"`
	CIDR       string `json:"cidr,omitempty"`
	PrefixList string `json:"prefix_list,omitempty"`
	Group      string `json:"group,omitempty"`
	Deny       bool   `json:"deny,omitempty"`
	Number     int    `json:"number,omitempty"`
}

// MaxPortRules bounds how many rules one security group or network ACL
// stores. A group with more keeps the first MaxPortRules and is marked
// incomplete, so a reader never takes the cut for the whole.
const MaxPortRules = 250

// portRulesMore marks a list cut at MaxPortRules.
const portRulesMore = "more"

// ProtocolName is the name a rule's protocol is stored under: AWS writes
// "-1" for every protocol and numbers for the common ones in network ACLs.
func ProtocolName(protocol string) string {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "-1", "all":
		return "all"
	case "6", "tcp":
		return "tcp"
	case "17", "udp":
		return "udp"
	case "1", "icmp":
		return "icmp"
	case "58", "icmpv6":
		return "icmpv6"
	}
	return strings.ToLower(strings.TrimSpace(protocol))
}

// EncodePortRules writes rules as one attribute value: one entry per rule,
// "; "-separated, each "<in|out> <number> <allow|deny> <protocol> <from>
// <to> <peer>". A list longer than MaxPortRules keeps the first
// MaxPortRules and ends with "more". No rules encode as "none", so an
// empty value still means not read.
func EncodePortRules(rules []PortRule) string {
	if len(rules) == 0 {
		return "none"
	}
	entries := make([]string, 0, min(len(rules), MaxPortRules)+1)
	for index, rule := range rules {
		if index == MaxPortRules {
			entries = append(entries, portRulesMore)
			break
		}
		direction, action := "in", "allow"
		if rule.Egress {
			direction = "out"
		}
		if rule.Deny {
			action = "deny"
		}
		peer := rule.CIDR
		switch {
		case rule.PrefixList != "":
			peer = rule.PrefixList
		case rule.Group != "":
			peer = rule.Group
		}
		if peer == "" {
			peer = "-"
		}
		entries = append(entries, strings.Join([]string{direction, strconv.Itoa(rule.Number), action, ProtocolName(rule.Protocol),
			strconv.Itoa(rule.FromPort), strconv.Itoa(rule.ToPort), peer}, " "))
	}
	return strings.Join(entries, "; ")
}

// DecodePortRules reads what EncodePortRules wrote. complete is false when
// the value is empty (not read), was cut at MaxPortRules, or holds an
// entry it can't read: a reader then knows the list is not the whole.
func DecodePortRules(value string) (rules []PortRule, complete bool) {
	if value == "" {
		return nil, false
	}
	if value == "none" {
		return nil, true
	}
	complete = true
	for _, entry := range strings.Split(value, "; ") {
		fields := strings.Fields(entry)
		if len(fields) != 7 {
			complete = false
			continue
		}
		number, numberErr := strconv.Atoi(fields[1])
		from, fromErr := strconv.Atoi(fields[4])
		to, toErr := strconv.Atoi(fields[5])
		if numberErr != nil || fromErr != nil || toErr != nil || (fields[0] != "in" && fields[0] != "out") || (fields[2] != "allow" && fields[2] != "deny") {
			complete = false
			continue
		}
		rule := PortRule{Egress: fields[0] == "out", Number: number, Deny: fields[2] == "deny", Protocol: fields[3], FromPort: from, ToPort: to}
		switch peer := fields[6]; {
		case strings.HasPrefix(peer, "pl-"):
			rule.PrefixList = peer
		case strings.HasPrefix(peer, "sg-") || strings.Contains(peer, "/sg-"):
			rule.Group = peer
		case peer != "-":
			rule.CIDR = peer
		}
		rules = append(rules, rule)
	}
	return rules, complete
}

// Covers reports whether a rule matches TCP traffic to port: its protocol
// is TCP or every protocol, and the port is in its range.
func (rule PortRule) Covers(port int) bool {
	switch rule.Protocol {
	case "all":
		return true
	case "tcp":
		return rule.FromPort <= port && port <= rule.ToPort
	}
	return false
}

// AllPorts reports whether a rule matches every TCP port: every protocol,
// or TCP over the whole port range.
func (rule PortRule) AllPorts() bool {
	return rule.Protocol == "all" || (rule.Protocol == "tcp" && rule.FromPort <= 1 && rule.ToPort >= 65535)
}
