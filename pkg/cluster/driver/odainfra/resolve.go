// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

// Package odainfra resolves provisioning inputs for pre-existing OdaInfra networks.
// VM creation and Ignition generation are intentionally separate stages.
package odainfra

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Masterminds/semver/v3"
	"github.com/oracle-cne/ocne/pkg/catalog/versions"
	clustertypes "github.com/oracle-cne/ocne/pkg/cluster/types"
	"github.com/oracle-cne/ocne/pkg/config/types"
	"github.com/oracle-cne/ocne/pkg/constants"
	log "github.com/sirupsen/logrus"
)

const imageOperatingSystem = "Oracle Linux OCK"

var imageBuildPattern = regexp.MustCompile(`(?i)^ock-(?P<version>\d+\.\d+)-(?P<date>\d{4}\.\d{2}\.\d{2})-(?P<number>\d+)$`)

type LookupAPI interface {
	ListImages(context.Context, string) ([]Image, error)
	GetNetwork(context.Context, string) (VMClusterNetwork, error)
}

type Image struct {
	ID              string `json:"id"`
	DisplayName     string `json:"displayName"`
	OperatingSystem string `json:"operatingSystem"`
	LifecycleState  string `json:"lifecycleState"`
	BuildIdentifier string `json:"buildIdentifier"`
	TimeCreated     string `json:"timeCreated"`
}

type VMClusterNetwork struct {
	ID               string      `json:"id"`
	InfrastructureID string      `json:"infrastructureId"`
	ConsumerType     string      `json:"consumerType"`
	LifecycleState   string      `json:"lifecycleState"`
	DNSServers       []string    `json:"dnsServers"`
	VMNetworks       []VMNetwork `json:"vmNetworks"`
}

type VMNetwork struct {
	NetworkType string `json:"networkType"`
	Netmask     string `json:"netmask"`
	Gateway     string `json:"gateway"`
	DomainName  string `json:"domainName"`
	// Prefix is the API's domain-name prefix, NOT an IPv4 CIDR prefix.
	Prefix string        `json:"prefix"`
	Nodes  []NetworkNode `json:"nodes"`
}

type NetworkNode struct {
	IP       string `json:"ip"`
	Hostname string `json:"hostname"`
}

type CustomerNetwork struct {
	Address    string
	Gateway    string
	DNSServers []string
	Hostname   string
}

// Node contains resolved defaults and inputs for a later AppVM create request.
// A nil data storage pointer must be serialized as JSON null, not omitted.
type Node struct {
	Name                 string
	VMNetworkID          string
	SSHPublicKey         string
	CPUsEnabled          int
	MemorySizeInGBs      int
	BootStorageSizeInGBs int
	DataStorageSizeInGBs *int
	Network              CustomerNetwork
}

type Plan struct {
	ControlPlaneNodes int
	CompartmentID     string
	InfrastructureID  string
	ImageID           string
	Nodes             []Node
}

// NodeGroup is one role (control plane or worker) and its node config.
type NodeGroup struct {
	Name       string // YAML key, used in error messages
	Role       clustertypes.NodeRole
	Count      int // how many nodes of this role are being created
	NodeConfig types.OdaInfraNodeGroup
}

// Validate checks inputs common to cluster creation and node joining.
func Validate(cc *types.ClusterConfig) error {
	if cc == nil {
		return fmt.Errorf("odainfra: cluster configuration is required")
	}
	if cc.Provider != constants.ProviderTypeOdaInfra {
		return fmt.Errorf("odainfra: provider must be odainfra")
	}
	if strings.TrimSpace(cc.Name) == "" {
		return fmt.Errorf("odainfra: cluster name is required")
	}
	if utf8.RuneCountInString(cc.Name) > 32 {
		return fmt.Errorf("odainfra: cluster name must be at most 32 characters")
	}
	dc := cc.Providers.OdaInfra
	if strings.TrimSpace(dc.CompartmentID) == "" {
		return fmt.Errorf("odainfra: compartmentId is required")
	}
	if strings.TrimSpace(dc.InfrastructureID) == "" {
		return fmt.Errorf("odainfra: infrastructureId is required")
	}
	// Validate vmNetworkIds for each role: the number of IDs must match the
	// number of nodes, and no ID may be blank, padded with spaces, or repeated.
	// Each role that creates nodes also needs its node configs and an SSH key
	// path, either its own sshPublicKeyPath or the top-level one.
	seen := map[string]bool{}
	for _, g := range nodeGroups(cc) {
		if g.Count > 0 {
			if _, _, _, _, err := parseNodeConfigs(g); err != nil {
				return err
			}
			if path, _ := sshKeyPath(cc, g); strings.TrimSpace(path) == "" {
				return fmt.Errorf("odainfra: sshPublicKeyPath is required: set it at top level or in %s", g.Name)
			}
		}
		ids := g.NodeConfig.VMNetworkIDs
		if len(ids) != g.Count {
			return fmt.Errorf("odainfra: %s.vmNetworkIds must contain exactly %d IDs, got %d", g.Name, g.Count, len(ids))
		}
		for _, id := range ids {
			if strings.TrimSpace(id) == "" || id != strings.TrimSpace(id) {
				return fmt.Errorf("odainfra: %s.vmNetworkIds contains an empty or whitespace-padded ID", g.Name)
			}
			if seen[id] {
				return fmt.Errorf("odainfra: duplicate vmNetworkId %q", id)
			}
			seen[id] = true
		}
	}
	return nil
}

// nodeGroups returns the control plane group followed by the worker group.
// The order matters: control plane nodes are always created first.
func nodeGroups(cc *types.ClusterConfig) []NodeGroup {
	dc := cc.Providers.OdaInfra
	return []NodeGroup{
		{"controlPlaneNodes", clustertypes.ControlPlaneRole, int(cc.ControlPlaneNodes), dc.ControlPlaneNodes},
		{"workerNodes", clustertypes.WorkerRole, int(cc.WorkerNodes), dc.WorkerNodes},
	}
}

// parseNodeConfigs reads the required cpusEnabled, memorySizeInGBs and
// bootStorageSizeInGBs of one role. There are no defaults: each must be set to
// a positive whole number. dataStorageSizeInGBs is optional: data is nil when it
// is not set.
func parseNodeConfigs(g NodeGroup) (cpus, memory, boot int, data *int, err error) {
	c := g.NodeConfig
	if cpus, err = parsePositiveInt(g.Name, "cpusEnabled", c.CPUsEnabled); err != nil {
		return 0, 0, 0, nil, err
	}
	if memory, err = parsePositiveInt(g.Name, "memorySizeInGBs", c.MemorySizeInGBs); err != nil {
		return 0, 0, 0, nil, err
	}
	if boot, err = parsePositiveInt(g.Name, "bootStorageSizeInGBs", c.BootStorageSizeInGBs); err != nil {
		return 0, 0, 0, nil, err
	}
	if strings.TrimSpace(c.DataStorageSizeInGBs) != "" {
		v, err := parsePositiveInt(g.Name, "dataStorageSizeInGBs", c.DataStorageSizeInGBs)
		if err != nil {
			return 0, 0, 0, nil, err
		}
		data = &v
	}
	return cpus, memory, boot, data, nil
}

// parsePositiveInt parses a required, positive whole number for the given role
// and field. Leading and trailing spaces are ignored.
func parsePositiveInt(group, field, raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, fmt.Errorf("odainfra: %s.%s is required", group, field)
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("odainfra: %s.%s must be a positive whole number, got %q", group, field, raw)
	}
	return v, nil
}

// sshKeyPath returns the SSH public key path for a role and the YAML field it
// came from. The role's own sshPublicKeyPath wins over the top-level one.
func sshKeyPath(cc *types.ClusterConfig, g NodeGroup) (path, field string) {
	if strings.TrimSpace(g.NodeConfig.SshPublicKeyPath) != "" {
		return g.NodeConfig.SshPublicKeyPath, g.Name + ".sshPublicKeyPath"
	}
	return cc.SshPublicKeyPath, "sshPublicKeyPath"
}

// loadSSHPublicKey reads the SSH public key that applies to the given role.
func loadSSHPublicKey(cc *types.ClusterConfig, g NodeGroup) (string, error) {
	keyPath, field := sshKeyPath(cc, g)
	if !filepath.IsAbs(keyPath) {
		keyPath = filepath.Join(cc.WorkingDirectory, keyPath)
	}
	data, err := os.ReadFile(keyPath)
	if err != nil {
		return "", fmt.Errorf("odainfra: read %s: %w", field, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// resolve assembles the provisioning plan after local validation.
func resolve(ctx context.Context, cc *types.ClusterConfig, api LookupAPI) (*Plan, error) {
	dc := cc.Providers.OdaInfra

	image, version, err := loadImage(ctx, api, dc.CompartmentID, cc.KubeVersion)
	if err != nil {
		return nil, err
	}
	if _, err := versions.GetKubernetesVersions(version); err != nil {
		return nil, fmt.Errorf("odainfra: image %q: %w", image.BuildIdentifier, err)
	}
	cc.KubeVersion = version
	if cc.OsTag == "" || cc.OsTag == constants.KubeVersion {
		cc.OsTag = version
	}

	nodes, err := resolveNodes(ctx, cc, api)
	if err != nil {
		return nil, err
	}

	log.Info("OdaInfra: validation completed")
	return &Plan{
		ControlPlaneNodes: int(cc.ControlPlaneNodes),
		CompartmentID:     dc.CompartmentID,
		InfrastructureID:  dc.InfrastructureID,
		ImageID:           image.ID,
		Nodes:             nodes,
	}, nil
}

func loadImage(ctx context.Context, api LookupAPI, compartmentID, requestedVersion string) (Image, string, error) {

	images, err := api.ListImages(ctx, compartmentID)
	if err != nil {
		return Image{}, "", fmt.Errorf("%w; VM network validation was not run", err)
	}

	image, version, err := selectImage(images, requestedVersion)
	if err != nil {
		return Image{}, "", err
	}

	log.WithFields(log.Fields{"imageId": image.ID, "displayName": image.DisplayName, "buildIdentifier": image.BuildIdentifier}).Debug("OdaInfra: selected AppVM image")
	return image, version, nil
}

// selectImage chooses the newest ACTIVE OCK build for the requested version,
// or for the highest available version when no version is requested.
func selectImage(images []Image, requestedVersion string) (Image, string, error) {
	requestedVersion = strings.TrimPrefix(strings.TrimSpace(requestedVersion), "v")
	var latest Image
	var latestBuild imageBuild

	for _, image := range images {
		if image.LifecycleState != "ACTIVE" || image.OperatingSystem != imageOperatingSystem || strings.TrimSpace(image.ID) == "" {
			continue
		}

		build, ok := parseImageBuild(image.BuildIdentifier)
		if !ok {
			continue
		}
		if requestedVersion != "" && build.version.Original() != requestedVersion {
			continue
		}
		if latest.ID == "" {
			latest, latestBuild = image, build
			continue
		}

		order := cmp.Or(build.version.Compare(latestBuild.version), cmp.Compare(build.date, latestBuild.date), cmp.Compare(build.number, latestBuild.number))
		if order == 0 {
			// An absent or malformed timestamp sorts before a valid timestamp.
			created, _ := time.Parse(time.RFC3339, image.TimeCreated)
			latestCreated, _ := time.Parse(time.RFC3339, latest.TimeCreated)
			order = cmp.Or(created.Compare(latestCreated), cmp.Compare(image.ID, latest.ID))
		}
		if order > 0 {
			latest, latestBuild = image, build
		}
	}

	if latest.ID == "" {
		if requestedVersion != "" {
			return Image{}, "", fmt.Errorf("no ODAINFRA AppVM image supports Kubernetes version %s", requestedVersion)
		}
		return Image{}, "", fmt.Errorf("no ODAINFRA AppVM image supports Kubernetes")
	}
	return latest, latestBuild.version.Original(), nil
}

type imageBuild struct {
	version *semver.Version
	date    string
	number  uint64
}

func parseImageBuild(identifier string) (imageBuild, bool) {
	parts := imageBuildPattern.FindStringSubmatch(identifier)
	if parts == nil {
		return imageBuild{}, false
	}
	version, err := semver.NewVersion(parts[imageBuildPattern.SubexpIndex("version")])
	if err != nil {
		return imageBuild{}, false
	}

	number, err := strconv.ParseUint(parts[imageBuildPattern.SubexpIndex("number")], 10, 64)
	if err != nil {
		return imageBuild{}, false
	}

	return imageBuild{
		version: version,
		date:    parts[imageBuildPattern.SubexpIndex("date")],
		number:  number,
	}, true
}

func nodeDisplayName(clusterName string, role clustertypes.NodeRole, number int) string {
	return fmt.Sprintf("%s-%s-%02d", clusterName, role, number)
}

func resolveNodes(ctx context.Context, cc *types.ClusterConfig, api LookupAPI) ([]Node, error) {
	infrastructureID := cc.Providers.OdaInfra.InfrastructureID
	vip, err := netip.ParseAddr(cc.VirtualIp)
	if cc.VirtualIp != "" && (err != nil || !vip.Is4() || !vip.IsGlobalUnicast()) {
		return nil, fmt.Errorf("odainfra: cluster virtualIp %q must be a unicast IPv4 address", cc.VirtualIp)
	}
	var nodes []Node
	hostnames, addresses := map[string]bool{}, map[string]bool{}

	for _, g := range nodeGroups(cc) {
		if g.Count == 0 {
			continue
		}
		cpus, memory, boot, data, err := parseNodeConfigs(g)
		if err != nil {
			return nil, err
		}
		key, err := loadSSHPublicKey(cc, g)
		if err != nil {
			return nil, err
		}
		for i, id := range g.NodeConfig.VMNetworkIDs {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			remote, err := api.GetNetwork(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("odainfra: network %s: %w", id, err)
			}

			network, err := resolveNetwork(remote, infrastructureID)
			if err != nil {
				return nil, fmt.Errorf("odainfra: network %s: %w", id, err)
			}

			if vip.IsValid() {
				nodeIPCIDR, _ := netip.ParsePrefix(network.Address) // validated by resolveNetwork
				if vip == nodeIPCIDR.Addr() {
					return nil, fmt.Errorf("odainfra: cluster virtualIp %s matches the IP selected for the new VM", vip)
				}
				if cc.VirtualIp == network.Gateway {
					return nil, fmt.Errorf("odainfra: cluster virtualIp %s matches the CLIENT gateway for VM IP %s", vip, nodeIPCIDR.Addr())
				}
				if g.Role == clustertypes.ControlPlaneRole {
					subnet := nodeIPCIDR.Masked()
					if !subnet.Contains(vip) {
						return nil, fmt.Errorf("odainfra: cluster virtualIp %s is outside subnet %s for new control-plane VM IP %s", vip, subnet, nodeIPCIDR.Addr())
					}
					if vip == subnet.Addr() || !subnet.Contains(vip.Next()) {
						return nil, fmt.Errorf("odainfra: cluster virtualIp %s is a reserved network or broadcast address in subnet %s for new control-plane VM IP %s", vip, subnet, nodeIPCIDR.Addr())
					}
				}
			}

			hostname := strings.ToLower(network.Hostname)
			address, _, _ := strings.Cut(network.Address, "/")
			if hostnames[hostname] || addresses[address] {
				return nil, fmt.Errorf("odainfra: network %s has a duplicate hostname %s or IPv4 address %s", id, hostname, address)
			}

			hostnames[hostname], addresses[address] = true, true

			nodes = append(nodes, Node{
				Name:                 nodeDisplayName(cc.Name, g.Role, i+1),
				VMNetworkID:          id,
				SSHPublicKey:         key,
				CPUsEnabled:          cpus,
				MemorySizeInGBs:      memory,
				BootStorageSizeInGBs: boot,
				DataStorageSizeInGBs: data,
				Network:              network,
			})
		}
	}
	return nodes, nil
}

func resolveNetwork(n VMClusterNetwork, infrastructureID string) (CustomerNetwork, error) {

	if n.LifecycleState != "VALIDATED" {
		return CustomerNetwork{}, fmt.Errorf("lifecycleState must be VALIDATED, got %q", n.LifecycleState)
	}

	if n.ConsumerType != "INSTANCE" {
		return CustomerNetwork{}, fmt.Errorf("consumerType must be INSTANCE, got %q", n.ConsumerType)
	}

	if n.InfrastructureID != infrastructureID {
		return CustomerNetwork{}, fmt.Errorf("infrastructureId does not match configured infrastructure")
	}

	var client *VMNetwork
	for i := range n.VMNetworks {
		if n.VMNetworks[i].NetworkType != "CLIENT" {
			continue
		}
		if client != nil {
			return CustomerNetwork{}, fmt.Errorf("multiple CLIENT networks are ambiguous")
		}
		client = &n.VMNetworks[i]
	}

	if client == nil {
		return CustomerNetwork{}, fmt.Errorf("CLIENT network is required")
	}

	if len(client.Nodes) != 1 {
		return CustomerNetwork{}, fmt.Errorf("CLIENT network must have exactly one node, got %d", len(client.Nodes))
	}

	node := client.Nodes[0]
	ip := net.ParseIP(node.IP).To4()

	if ip == nil {
		return CustomerNetwork{}, fmt.Errorf("invalid enp1s0 IPv4 address %q", node.IP)
	}

	mask := net.ParseIP(client.Netmask).To4()
	prefix, bits := net.IPMask(mask).Size()
	if bits != 32 {
		return CustomerNetwork{}, fmt.Errorf("invalid IPv4 netmask %q", client.Netmask)
	}

	if net.ParseIP(client.Gateway).To4() == nil {
		return CustomerNetwork{}, fmt.Errorf("invalid enp1s0 IPv4 gateway %q", client.Gateway)
	}

	if len(n.DNSServers) == 0 {
		return CustomerNetwork{}, fmt.Errorf("dnsServers is required")
	}

	for _, dns := range n.DNSServers {
		if net.ParseIP(dns) == nil {
			return CustomerNetwork{}, fmt.Errorf("invalid DNS server %q", dns)
		}
	}

	return CustomerNetwork{
		Address:    ip.String() + "/" + strconv.Itoa(prefix),
		Gateway:    client.Gateway,
		DNSServers: append([]string(nil), n.DNSServers...),
		Hostname:   node.Hostname + "." + client.DomainName,
	}, nil
}
