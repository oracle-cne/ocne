// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package odainfra

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"strings"

	ign34 "github.com/coreos/ignition/v2/config/v3_4"
	igntypes "github.com/coreos/ignition/v2/config/v3_4/types"
	"github.com/oracle-cne/ocne/pkg/cluster/ignition"
	"github.com/vincent-petithory/dataurl"
)

const (
	customerInterface = "enp1s0"
	enp1s0Path        = "/etc/NetworkManager/system-connections/10-enp1s0-static.nmconnection"
	enp2s0Path        = "/etc/NetworkManager/system-connections/10-enp2s0-static.nmconnection"
	enp1s0Profile     = `[connection]
id=enp1s0-static
type=802-3-ethernet
interface-name=enp1s0
autoconnect=true
[802-3-ethernet]
[ipv4]
method=manual
address1=%s
gateway=%s
dns=%s;
[ipv6]
method=auto
`
	enp2s0Profile = `[connection]
id=enp2s0-static
type=802-3-ethernet
interface-name=enp2s0
autoconnect=true
[802-3-ethernet]
mtu=1500
[ipv6]
method=auto
[ipv4]
method=manual
never-default=true
`
)

// CreateVMInstancePayload is the OdaInfra POST /20251101/vmInstances body.
// IgnitionConfig is Base64 of the COMPLETE final Ignition JSON. It is mandatory.
// DataStorageSizeInGBs deliberately has no omitempty: nil must become JSON null.
type CreateVMInstancePayload struct {
	CompartmentID        string   `json:"compartmentId"`
	DisplayName          string   `json:"displayName"`
	InfrastructureID     string   `json:"infrastructureId"`
	CPUsEnabled          int      `json:"cpusEnabled"`
	MemorySizeInGBs      int      `json:"memorySizeInGBs"`
	BootStorageSizeInGBs int      `json:"bootStorageSizeInGBs"`
	DataStorageSizeInGBs *int     `json:"dataStorageSizeInGBs"`
	SSHPublicKeys        []string `json:"sshPublicKeys"`
	VMNetworkID          string   `json:"vmNetworkId"`
	ImageID              string   `json:"imageId"`
	IgnitionConfig       string   `json:"ignitionConfig"`
}

// buildPayload adds the shared bootstrap Ignition to OdaInfra's infrastructure inputs.
func buildPayload(plan *Plan, node Node, ignitionJSON []byte) CreateVMInstancePayload {
	return CreateVMInstancePayload{
		CompartmentID: plan.CompartmentID, DisplayName: node.Name,
		InfrastructureID: plan.InfrastructureID, CPUsEnabled: node.CPUsEnabled,
		MemorySizeInGBs: node.MemorySizeInGBs, BootStorageSizeInGBs: node.BootStorageSizeInGBs,
		DataStorageSizeInGBs: node.DataStorageSizeInGBs, SSHPublicKeys: []string{node.SSHPublicKey},
		VMNetworkID: node.VMNetworkID, ImageID: plan.ImageID,
		IgnitionConfig: base64.StdEncoding.EncodeToString(ignitionJSON),
	}
}

// buildGuestNetworkAndSSHIgnition prepares the guest settings for the node's bootstrap Ignition.
func buildGuestNetworkAndSSHIgnition(node Node) (*igntypes.Config, error) {
	raw, err := BuildIgnition(node)
	if err != nil {
		return nil, err
	}

	return ignition.FromBytes(raw)
}

// BuildIgnition returns guest Ignition 3.4 JSON using the resolved customer
// network and the node's SSH key, loaded from its sshPublicKeyPath. passwordHash is
// intentionally omitted. The shared bootstrap flow adds init/join configuration.
func BuildIgnition(node Node) ([]byte, error) {
	network := node.Network
	if node.SSHPublicKey == "" || network.Address == "" || network.Gateway == "" || len(network.DNSServers) == 0 || network.Hostname == "" {
		return nil, fmt.Errorf("resolved SSH key, enp1s0 address, gateway, DNS and hostname are required")
	}

	keyFile, err := gzipIgnitionFile("/var/home/opc/.ssh/authorized_keys", node.SSHPublicKey+"\n")
	if err != nil {
		return nil, err
	}
	opcUser := igntypes.NodeUser{Name: ref("opc")}
	opcGroup := igntypes.NodeGroup{Name: ref("opc")}
	keyFile.User, keyFile.Group = opcUser, opcGroup

	enp1s0 := fmt.Sprintf(enp1s0Profile, network.Address, network.Gateway, strings.Join(network.DNSServers, ";"))
	enp1s0File, err := gzipIgnitionFile(enp1s0Path, enp1s0)
	if err != nil {
		return nil, err
	}

	enp2s0File, err := gzipIgnitionFile(enp2s0Path, enp2s0Profile)
	if err != nil {
		return nil, err
	}

	// OdaInfra substitutes the address in this plain data URL before provisioning.
	enp2s0File.Append = []igntypes.Resource{{Source: ref("data:,address1=ENS4_IP_ADDR/25")}}

	sshDir := igntypes.Directory{
		Node:               igntypes.Node{Path: "/var/home/opc/.ssh", User: opcUser, Group: opcGroup},
		DirectoryEmbedded1: igntypes.DirectoryEmbedded1{Mode: ref(0700)},
	}

	sudoers := ignitionFile("/etc/sudoers", 0440, igntypes.Resource{}, false)
	sudoers.Append = []igntypes.Resource{dataResource("\n#includedir /etc/sudoers.d\n")}
	guest := igntypes.Config{
		Ignition: igntypes.Ignition{Version: "3.4.0"},
		Passwd:   igntypes.Passwd{Users: []igntypes.PasswdUser{{Name: "opc", Groups: []igntypes.Group{"root"}}}},
		Storage: igntypes.Storage{
			Directories: []igntypes.Directory{sshDir},
			Files: []igntypes.File{
				keyFile, enp1s0File, enp2s0File,
				ignitionFile("/etc/ssh/sshd_config.d/20-enable-passwords.conf", 0644, dataResource("PasswordAuthentication yes\nPubkeyAuthentication yes\n"), true),
				ignitionFile("/etc/sudoers.d/90-opc", 0440, dataResource("opc ALL=(ALL) NOPASSWD: ALL\n"), false),
				sudoers,
				ignitionFile("/etc/hostname", 0644, dataResource(network.Hostname+"\n"), true),
			},
		},
	}

	raw, err := ignition.MarshalIgnition(&guest)
	if err != nil {
		return nil, err
	}

	if err := validateIgnition(raw); err != nil {
		return nil, err
	}

	return raw, nil
}

func validateIgnition(raw []byte) error {
	if _, report, err := ign34.Parse(raw); err != nil || report.String() != "" {
		return fmt.Errorf("invalid generated Ignition: %v %s", err, report.String())
	}
	return nil
}

func ignitionFile(path string, mode int, contents igntypes.Resource, overwrite bool) igntypes.File {
	file := igntypes.File{
		Node:          igntypes.Node{Path: path},
		FileEmbedded1: igntypes.FileEmbedded1{Mode: ref(mode), Contents: contents},
	}
	if overwrite {
		file.Overwrite = ref(true)
	}
	return file
}

func gzipIgnitionFile(path, contents string) (igntypes.File, error) {
	resource, err := gzipResource(contents)
	if err != nil {
		return igntypes.File{}, fmt.Errorf("encode %s: %w", path, err)
	}
	return ignitionFile(path, 0600, resource, true), nil
}

func dataResource(contents string) igntypes.Resource {
	return igntypes.Resource{Compression: ref(""), Source: ref("data:," + dataurl.EscapeString(contents))}
}
func gzipResource(contents string) (igntypes.Resource, error) {
	var buf bytes.Buffer
	compressor, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return igntypes.Resource{}, err
	}
	if _, err := compressor.Write([]byte(contents)); err != nil {
		return igntypes.Resource{}, err
	}
	if err := compressor.Close(); err != nil {
		return igntypes.Resource{}, err
	}
	return igntypes.Resource{Compression: ref("gzip"), Source: ref("data:;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()))}, nil
}

func ref[T any](value T) *T { return &value }
