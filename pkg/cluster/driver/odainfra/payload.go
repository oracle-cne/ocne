// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package odainfra

import (
	"encoding/base64"
	"fmt"

	ign34 "github.com/coreos/ignition/v2/config/v3_4"
	igntypes "github.com/coreos/ignition/v2/config/v3_4/types"
	"github.com/oracle-cne/ocne/pkg/cluster/ignition"
	"github.com/vincent-petithory/dataurl"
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

// buildGuestIgnition prepares the guest settings for the node's bootstrap Ignition.
func buildGuestIgnition(node Node) (*igntypes.Config, error) {
	raw, err := BuildIgnition(node)
	if err != nil {
		return nil, err
	}

	return ignition.FromBytes(raw)
}

// BuildIgnition returns guest Ignition 3.4 JSON for the opc account and hostname.
func BuildIgnition(node Node) ([]byte, error) {
	hostname := node.Network.Hostname
	if hostname == "" {
		return nil, fmt.Errorf("resolved hostname is required")
	}

	sudoers := ignitionFile("/etc/sudoers", 0440, igntypes.Resource{}, false)
	sudoers.Append = []igntypes.Resource{dataResource("\n#includedir /etc/sudoers.d\n")}
	guest := igntypes.Config{
		Ignition: igntypes.Ignition{Version: "3.4.0"},
		Passwd:   igntypes.Passwd{Users: []igntypes.PasswdUser{{Name: "opc", Groups: []igntypes.Group{"root"}}}},
		Storage: igntypes.Storage{
			Files: []igntypes.File{
				ignitionFile("/etc/ssh/sshd_config.d/20-enable-passwords.conf", 0644, dataResource("PasswordAuthentication yes\nPubkeyAuthentication yes\n"), true),
				ignitionFile("/etc/sudoers.d/90-opc", 0440, dataResource("opc ALL=(ALL) NOPASSWD: ALL\n"), false),
				sudoers,
				ignitionFile("/etc/hostname", 0644, dataResource(hostname+"\n"), true),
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

func dataResource(contents string) igntypes.Resource {
	return igntypes.Resource{Compression: ref(""), Source: ref("data:," + dataurl.EscapeString(contents))}
}

func ref[T any](value T) *T { return &value }
