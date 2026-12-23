// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package odainfra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	igntypes "github.com/coreos/ignition/v2/config/v3_4/types"
	clustertypes "github.com/oracle-cne/ocne/pkg/cluster/types"
	conftypes "github.com/oracle-cne/ocne/pkg/config/types"
	"github.com/oracle-cne/ocne/pkg/constants"
	"github.com/oracle-cne/ocne/pkg/k8s"
	"github.com/oracle-cne/ocne/pkg/k8s/client"
	"github.com/oracle/oci-go-sdk/v65/common"
	log "github.com/sirupsen/logrus"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

// VMInstance contains the identity and lifecycle fields returned by the public
// OdaInfra VmInstance model. ACTIVE is the API's successful provisioned state.
type VMInstance struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	LifecycleState   string `json:"lifecycleState"`
	LifecycleDetails string `json:"lifecycleDetails"`
}

type CreatedVM struct {
	VMInstance
	WorkRequestID string
}

type ProvisioningAPI interface {
	LookupAPI
	CreateVM(context.Context, CreateVMInstancePayload) (CreatedVM, error)
	GetVM(context.Context, string) (VMInstance, error)
	DeleteVM(context.Context, string) error
	CreateOcneCluster(context.Context, string, vmState) (string, error)
	GetOcneCluster(context.Context, string) (createOcneClusterResponse, error)
	UpdateOcneCluster(context.Context, string, updateOcneClusterDetails) error
	DeleteOcneCluster(context.Context, string) error
}

// ProvisionResult is returned even on partial failure. IDs and work-request IDs
// describe creation responses, not proof of Kubernetes bootstrap or readiness.
type ProvisionResult struct {
	KubeconfigPath string
	APIEndpoint    string
	OcneClusterID  string
	VMs            []CreatedVM
}

// savedVM is one AppVM of a cluster.
type savedVM struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

// vmState records the DataCC cluster OCID and the AppVMs created by start and join.
// It is saved locally and published to Kubernetes as JSON.
type vmState struct {
	DisplayName           string    `json:"displayName"`
	KubernetesVersion     string    `json:"kubernetesVersion"`
	ClusterID             string    `json:"clusterID,omitempty"`
	ControlPlaneNodeCount int       `json:"controlPlaneNodeCount"`
	WorkerNodeCount       int       `json:"workerNodeCount"`
	ControlPlaneNodes     []savedVM `json:"controlPlaneNodes"`
	WorkerNodes           []savedVM `json:"workerNodes"`
}

const (
	vmSecretNamespace       = constants.OCNESystemNamespace
	vmSecretTimeout         = 30 * time.Second
	vmStateSecretNameFormat = "odainfra-%s.json"
)

const (
	deleteTimeout              = 15 * time.Minute
	vmTimeout                  = 45 * time.Minute
	controlPlaneInitTimeout    = 5 * time.Minute
	clusterRegistrationTimeout = 5 * time.Minute
)

// createVMs provisions each VM in order and waits for CP1 initialization
// before generating joins. Each VM retains its own 45-minute deadline.
func (d *OdaInfraDriver) createVMs(ctx context.Context, plan *Plan, initIgnition []byte) error {
	seen := map[string]bool{}

	log.Infof("OdaInfra: provisioning %d AppVMs sequentially", len(plan.Nodes))
	if err := ctx.Err(); err != nil {
		return err
	}

	firstControlPlane := plan.Nodes[0]
	if err := d.provisionVM(ctx, plan, firstControlPlane, clustertypes.ControlPlaneRole, initIgnition, seen, true); err != nil {
		return fmt.Errorf("%s: %w", firstControlPlane.Name, err)
	}
	d.syncClusterRegistration(ctx, plan.CompartmentID)
	if err := d.pushVMState(); err != nil {
		log.WithError(err).Warn("OdaInfra: could not publish the AppVM state to the cluster; will retry")
	}

	if len(plan.Nodes) > 1 {
		if err := ctx.Err(); err != nil {
			return err
		}
		joinToken, caCertHashes, err := k8s.CreateJoin(d.KubeconfigPath)
		if err != nil {
			return err
		}
		if err := d.provisionJoiningVMs(ctx, plan, 1, seen, joinToken, caCertHashes); err != nil {
			return err
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	log.Infof("OdaInfra: all %d AppVMs are ACTIVE", len(d.Result.VMs))
	log.Infof("OdaInfra: kubeconfig saved to %s", d.Result.KubeconfigPath)
	return nil
}

// syncClusterRegistration registers or updates the saved AppVM state in DataCC.
func (d *OdaInfraDriver) syncClusterRegistration(ctx context.Context, compartmentID string) {
	state, err := readVMState(d.vmStatePath)
	if err != nil || (len(state.ControlPlaneNodes) == 0 && len(state.WorkerNodes) == 0) {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, clusterRegistrationTimeout)
	defer cancel()

	clusterID := state.ClusterID
	if clusterID == "" {
		clusterID, err := d.api.CreateOcneCluster(ctx, compartmentID, state)
		if err == nil {
			d.Result.OcneClusterID = clusterID
			state.ClusterID = clusterID
			_ = writeVMState(d.vmStatePath, state)
		}
		return
	}
	d.Result.OcneClusterID = clusterID

	if err := d.mergeRegisteredVMs(ctx, clusterID, &state); err != nil {
		return
	}
	_ = d.api.UpdateOcneCluster(ctx, clusterID, updateOcneClusterDetails{clusterNodeDetails: new(ocneClusterNodeDetails(state))})
}

func (d *OdaInfraDriver) mergeRegisteredVMs(ctx context.Context, clusterID string, state *vmState) error {
	registration, err := d.api.GetOcneCluster(ctx, clusterID)
	if err != nil {
		return err
	}
	state.merge(vmState{
		ControlPlaneNodes: registration.ControlPlaneNodes,
		WorkerNodes:       registration.WorkerNodes,
	})
	return nil
}

func (d *OdaInfraDriver) validateJoinConfig(controlPlaneNodes, workerNodes int) error {
	d.Config.ControlPlaneNodes = uint16(controlPlaneNodes)
	d.Config.WorkerNodes = uint16(workerNodes)
	if int(d.Config.ControlPlaneNodes) != controlPlaneNodes || int(d.Config.WorkerNodes) != workerNodes {
		return fmt.Errorf("requested node counts do not fit the cluster configuration")
	}
	// Roles that are not being joined carry no node settings, so stale values
	// from the cached cluster or the join file cannot leak into the plan.
	if controlPlaneNodes == 0 {
		d.Config.Providers.OdaInfra.ControlPlaneNodes = conftypes.OdaInfraNodeGroup{}
	}
	if workerNodes == 0 {
		d.Config.Providers.OdaInfra.WorkerNodes = conftypes.OdaInfraNodeGroup{}
	}
	if d.api == nil {
		return fmt.Errorf("odainfra: provisioning API is required")
	}
	return Validate(d.Config)
}

// prepareJoin resolves the existing cluster and validates the new VM networks.
func (d *OdaInfraDriver) prepareJoin(ctx context.Context, role clustertypes.NodeRole) (*Plan, error) {
	restConfig, err := client.GetKubeConfig(d.KubeconfigPath)
	if err != nil {
		return nil, err
	}

	restConfig.Timeout = 10 * time.Second
	cli, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, err
	}

	existing, err := k8s.GetNodeList(cli)
	if err != nil {
		return nil, fmt.Errorf("contact existing cluster: %w", err)
	}
	if len(existing.Items) == 0 {
		return nil, fmt.Errorf("existing cluster has no registered nodes")
	}

	endpoint, err := k8s.GetControlPlaneEndpoint(restConfig)
	if err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid cluster endpoint %q: %w", endpoint, err)
	}
	bindPort, err := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || bindPort == 0 {
		return nil, fmt.Errorf("invalid cluster endpoint %q", endpoint)
	}
	if d.Config.VirtualIp != "" && d.Config.VirtualIp != host {
		return nil, fmt.Errorf("configured virtualIp %s differs from the actual cluster endpoint %s", d.Config.VirtualIp, host)
	}
	// An uncached control-plane join must use the running API server's port.
	// In odainfra the internal balancer is the only mode with a separate listener.
	if role == clustertypes.ControlPlaneRole {
		slices, err := cli.DiscoveryV1().EndpointSlices("default").List(ctx, metav1.ListOptions{
			LabelSelector: "kubernetes.io/service-name=kubernetes",
		})
		if err != nil {
			return nil, fmt.Errorf("read Kubernetes API backend port: %w", err)
		}
		var backend uint16
	findHTTPSPort:
		for _, slice := range slices.Items {
			for _, p := range slice.Ports {
				if p.Name != nil && *p.Name == "https" && p.Port != nil {
				// Fetches the Kubernetes API server port from the default/kubernetes endpoint slice
					backend = uint16(*p.Port)
					break findHTTPSPort
				}
			}
		}
		if backend == 0 { 
			return nil, fmt.Errorf("Kubernetes API backend port is unavailable")
		}
		if backend != uint16(bindPort) {
			d.Config.VirtualIp = host
			d.Config.KubeAPIServerBindPortAlt = backend
		} else if d.Config.VirtualIp != "" {
		// When Virtual IP is configured, the backend (Kubernetes API server) port cannot be equal to the bind port
			return nil, fmt.Errorf("configured virtualIp is not an internal load balancer endpoint")
		}
	}
	d.Result.APIEndpoint = endpoint
	d.Config.KubeAPIServerBindPort = uint16(bindPort)
	if d.Config.Registry == "" {
		d.Config.Registry = constants.ContainerRegistry
	}

	plan, err := resolve(ctx, d.Config, d.api)
	if err != nil {
		return nil, err
	}

	// Check every new VM against the existing cluster before creating any.
	hostnames, addresses := map[string]bool{}, map[string]bool{}
	existingRoleCount := 0
	for _, node := range existing.Items {
		hostnames[strings.ToLower(node.Name)] = true
		for _, address := range node.Status.Addresses {
			addresses[address.Address] = true
		}
		if k8s.IsControlPlane(&node) == (role == clustertypes.ControlPlaneRole) {
			existingRoleCount++
		}
	}
	for i, node := range plan.Nodes {
		ip, _, _ := strings.Cut(node.Network.Address, "/")
		hostname := strings.ToLower(node.Network.Hostname)
		if ip == host {
			return nil, fmt.Errorf("IP %s to be used for VM %s conflicts with the existing cluster API endpoint address", ip, hostname)
		}
		if hostnames[hostname] || addresses[ip] {
			return nil, fmt.Errorf("node %s or IP %s already exists; vmNetworkIds must describe new, distinct VMs", hostname, ip)
		}
		plan.Nodes[i].Name = nodeDisplayName(d.Config.Name, role, existingRoleCount+i+1)
	}

	return plan, nil
}

func (d *OdaInfraDriver) provisionJoiningVMs(ctx context.Context, plan *Plan, startIndex int, seen map[string]bool, joinToken string, caCertHashes []string) error {
	for index := startIndex; index < len(plan.Nodes); index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		node := plan.Nodes[index]
		guest, err := buildGuestIgnition(node)
		if err != nil {
			return err
		}

		role := clustertypes.WorkerRole
		if index < plan.ControlPlaneNodes {
			role = clustertypes.ControlPlaneRole
		}

		ignitionJSON, err := d.joinIgnition(role, joinToken, caCertHashes, guest)
		if err != nil {
			return fmt.Errorf("prepare %s join: %w", node.Name, err)
		}

		if err := d.provisionVM(ctx, plan, node, role, ignitionJSON, seen, false); err != nil {
			return fmt.Errorf("%s: %w", node.Name, err)
		}
		d.syncClusterRegistration(ctx, plan.CompartmentID)
		if err := d.pushVMState(); err != nil {
			log.WithError(err).Warn("OdaInfra: could not publish the AppVM state to the cluster; will retry")
		}
	}
	return nil
}

func (d *OdaInfraDriver) provisionVM(ctx context.Context, plan *Plan, node Node, role clustertypes.NodeRole, ignition []byte, seen map[string]bool, waitForInit bool) error {
	payload := buildPayload(plan, node, ignition)
	vmCtx, cancel := context.WithTimeout(ctx, vmTimeout)
	defer cancel()

	if err := d.createAndMonitor(vmCtx, payload, role, seen); err != nil {
		return err
	}

	if waitForInit {
		log.Info("OdaInfra: waiting for control-plane initialization")

		initCtx, cancelInit := context.WithTimeout(vmCtx, controlPlaneInitTimeout)
		defer cancelInit()
		if err := waitForControlPlane(initCtx, d.KubeconfigPath); err != nil {
			return err
		}

		log.Info("OdaInfra: control plane initialized")
	}

	return vmCtx.Err()
}

// waitForControlPlane waits until Kubernetes reports a registered node.
func waitForControlPlane(ctx context.Context, kubeconfigPath string) error {
	config, err := client.GetKubeConfig(kubeconfigPath)
	if err != nil {
		return err
	}

	config.Timeout = 10 * time.Second
	cli, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}

	err = wait.PollUntilContextCancel(ctx, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		nodes, err := cli.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			return false, err
		}

		if err != nil {
			log.WithError(err).Debug("Waiting for Kubernetes to list nodes")
			return false, nil
		}

		return len(nodes.Items) > 0, nil
	})

	if err != nil {
		return fmt.Errorf("wait for control-plane node registration: %w", err)
	}

	return nil
}

// vmReady classifies the lifecycle response while retaining backend details in
// errors. Unknown states fail closed instead of polling indefinitely.
func vmReady(vm VMInstance) (bool, error) {
	switch vm.LifecycleState {
	case "ACTIVE":
		return true, nil
	case "CREATING", "CREATING_IMAGE", "UPDATING":
		return false, nil
	case "FAILED", "CANCELLED", "CANCELED", "INACTIVE", "DELETING", "DELETED":
		return false, fmt.Errorf("odainfra: %s (%s) did not become ACTIVE: %s: %s", vm.DisplayName, vm.ID, vm.LifecycleState, vm.LifecycleDetails)
	default:
		return false, fmt.Errorf("odainfra: %s (%s) returned unrecognized lifecycleState %q: %s", vm.DisplayName, vm.ID, vm.LifecycleState, vm.LifecycleDetails)
	}
}

// monitorVM confirms each creation with at least one GET, even if POST said ACTIVE.
func monitorVM(ctx context.Context, api ProvisioningAPI, vm *CreatedVM) error {
	log.Infof("OdaInfra: %s : Monitoring", vm.DisplayName)

	if err := ctx.Err(); err != nil {
		return err
	}

	// Poll immediately, then wait 10 seconds between completed requests.
	delay := wait.Backoff{Duration: 10 * time.Second}.DelayFunc()
	return delay.Until(ctx, true, true, func(ctx context.Context) (bool, error) {
		current, err := api.GetVM(ctx, vm.ID)
		if err != nil {
			return false, fmt.Errorf("odainfra: monitor %s (%s): %w", vm.DisplayName, vm.ID, err)
		}

		if current.ID != vm.ID {
			return false, fmt.Errorf("odainfra: monitor %s: returned VM id %q does not match %q", vm.DisplayName, current.ID, vm.ID)
		}

		if vm.LifecycleState != current.LifecycleState {
			log.Infof("OdaInfra: %s : %s", vm.DisplayName, strings.Title(strings.ToLower(current.LifecycleState)))
		}

		vm.LifecycleState = current.LifecycleState
		vm.LifecycleDetails = current.LifecycleDetails
		return vmReady(vm.VMInstance)
	})
}

func provisioningFailure(result *ProvisionResult, err error) (*ProvisionResult, error) {
	ids := make([]string, 0, len(result.VMs))
	for _, vm := range result.VMs {
		switch {
		case vm.ID != "":
			ids = append(ids, vm.ID)
		case vm.WorkRequestID != "":
			ids = append(ids, "work request "+vm.WorkRequestID)
		}
	}

	if len(ids) > 0 {
		err = fmt.Errorf("%w; tracked IDs: %s", err, strings.Join(ids, ", "))
	}

	return result, fmt.Errorf("odainfra: provisioning failed: %w", err)
}

// createAndMonitor records the accepted VM before waiting for ACTIVE.
func (d *OdaInfraDriver) createAndMonitor(ctx context.Context, payload CreateVMInstancePayload, role clustertypes.NodeRole, seen map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	log.Infof("OdaInfra: creating %s", payload.DisplayName)
	created, createErr := d.api.CreateVM(ctx, payload)
	created.DisplayName = payload.DisplayName

	if created.ID != "" || created.WorkRequestID != "" {
		d.Result.VMs = append(d.Result.VMs, created)
		log.Infof("OdaInfra: %s : Create Submitted", created.DisplayName)
	}

	if createErr != nil {
		return fmt.Errorf("create %s: %w", payload.DisplayName, createErr)
	}

	if created.ID == "" {
		return fmt.Errorf("create %s returned no VM id (work request %s)", payload.DisplayName, created.WorkRequestID)
	}

	if seen[created.ID] {
		return fmt.Errorf("create %s returned duplicate VM id %s", payload.DisplayName, created.ID)
	}

	seen[created.ID] = true
	if err := d.recordVM(created, role); err != nil {
		return fmt.Errorf("save AppVM state: %w", err)
	}

	// Fail immediately when POST itself reports a terminal failure. Empty POST
	// states are allowed because the following GET confirms the actual state.
	if created.LifecycleState != "" {
		if _, err := vmReady(created.VMInstance); err != nil {
			return err
		}
	}

	// Do not start another VM until this asynchronous creation is ACTIVE.
	if err := monitorVM(ctx, d.api, &d.Result.VMs[len(d.Result.VMs)-1]); err != nil {
		return err
	}

	return ctx.Err()
}

func (d *OdaInfraDriver) joinIgnition(role clustertypes.NodeRole, joinToken string, caCertHashes []string, guest *igntypes.Config) ([]byte, error) {
	if role == clustertypes.ControlPlaneRole {
		if err := k8s.UploadCertificates(d.KubeconfigPath, d.UploadCertificateKey); err != nil {
			return nil, err
		}
	}

	ign, err := d.ignitionForNode(role, true, joinToken, caCertHashes, guest)
	if err != nil {
		return nil, err
	}

	if err := validateIgnition(ign); err != nil {
		return nil, err
	}
	return ign, nil
}

// vmStatePath is the per-cluster file that start and join keep up to date.
// Upstream ocne never reads it, so it is safe next to the shared cache.
func vmStatePath(clusterName string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, constants.UserConfigDir, fmt.Sprintf(vmStateSecretNameFormat, clusterName)), nil
}

// readVMState treats a missing file as an empty state.
func readVMState(path string) (vmState, error) {
	var state vmState
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}

	return state, json.Unmarshal(raw, &state)
}

func writeVMState(path string, state vmState) error {
	state.ControlPlaneNodes = append([]savedVM{}, state.ControlPlaneNodes...)
	state.WorkerNodes = append([]savedVM{}, state.WorkerNodes...)
	state.ControlPlaneNodeCount = len(state.ControlPlaneNodes)
	state.WorkerNodeCount = len(state.WorkerNodes)
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0600)
}

// vms lists every AppVM in the state, workers first, so delete removes
// them before the control plane.
func (s vmState) vms() []savedVM {
	return append(append([]savedVM{}, s.WorkerNodes...), s.ControlPlaneNodes...)
}

// merge adds the VMs of other that s does not know by ID, and fills in any
// detail s is missing. Existing entries are never changed or removed.
func (s *vmState) merge(other vmState) {
	if s.DisplayName == "" {
		s.DisplayName = other.DisplayName
	}
	if s.KubernetesVersion == "" {
		s.KubernetesVersion = other.KubernetesVersion
	}
	if s.ClusterID == "" {
		s.ClusterID = other.ClusterID
	}
	known := map[string]bool{}
	for _, vm := range s.vms() {
		known[vm.ID] = true
	}
	add := func(vms, extra []savedVM) []savedVM {
		for _, vm := range extra {
			if vm.ID != "" && !known[vm.ID] {
				known[vm.ID] = true
				vms = append(vms, vm)
			}
		}
		return vms
	}
	s.ControlPlaneNodes = add(s.ControlPlaneNodes, other.ControlPlaneNodes)
	s.WorkerNodes = add(s.WorkerNodes, other.WorkerNodes)
}

// recordVM saves a VM that was just created, so delete can find it later.
func (d *OdaInfraDriver) recordVM(vm CreatedVM, role clustertypes.NodeRole) error {
	state, err := readVMState(d.vmStatePath)
	if err != nil {
		return err
	}
	created := vmState{
		DisplayName:       d.Name,
		KubernetesVersion: d.Config.KubeVersion,
		ClusterID:         d.Result.OcneClusterID,
	}
	saved := []savedVM{{ID: vm.ID, DisplayName: vm.DisplayName}}
	if role == clustertypes.ControlPlaneRole {
		created.ControlPlaneNodes = saved
	} else {
		created.WorkerNodes = saved
	}
	state.merge(created)
	return writeVMState(d.vmStatePath, state)
}

// pushVMState publishes the state file to the cluster, replacing any secret
// that is already there. The file is left in place.
func (d *OdaInfraDriver) pushVMState() error {
	raw, err := os.ReadFile(d.vmStatePath)
	if err != nil {
		return fmt.Errorf("read AppVM state: %w", err)
	}

	config, err := client.GetKubeConfig(d.KubeconfigPath)
	if err != nil {
		return err
	}

	config.Timeout = vmSecretTimeout
	cli, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}

	if err := k8s.CreateNamespaceIfNotExists(cli, vmSecretNamespace); err != nil {
		return err
	}

	// The secret and its key are both named after the local file.
	secretName := filepath.Base(d.vmStatePath)

	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: vmSecretNamespace},
		Type:       v1.SecretTypeOpaque,
		Data:       map[string][]byte{secretName: raw},
	}

	_, err = cli.CoreV1().Secrets(vmSecretNamespace).Update(context.Background(), secret, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		err = k8s.CreateSecret(cli, vmSecretNamespace, secret)
	}
	if err != nil {
		return fmt.Errorf("publish AppVM state to secret %s/%s: %w", vmSecretNamespace, secretName, err)
	}

	return nil
}

// pullVMState fills in AppVMs and the OCID missing from the local state.
// A cluster without the secret leaves the file as it is.
func (d *OdaInfraDriver) pullVMState() error {
	config, err := client.GetKubeConfig(d.KubeconfigPath)
	if err != nil {
		return err
	}

	config.Timeout = vmSecretTimeout
	cli, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}

	secretName := filepath.Base(d.vmStatePath)
	secret, err := k8s.GetSecret(cli, vmSecretNamespace, secretName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read AppVM state from secret %s/%s: %w", vmSecretNamespace, secretName, err)
	}

	var remote vmState
	if err := json.Unmarshal(secret.Data[secretName], &remote); err != nil {
		return fmt.Errorf("parse AppVM state in secret %s/%s: %w", vmSecretNamespace, secretName, err)
	}

	local, err := readVMState(d.vmStatePath)
	if err != nil {
		return fmt.Errorf("read AppVM state: %w", err)
	}

	local.merge(remote)

	return writeVMState(d.vmStatePath, local)
}

// deleteVMs deletes workers, then control planes, keeping the bootstrap
// control plane until last. It waits up to 15 minutes for each VM to disappear.
func (d *OdaInfraDriver) deleteVMs(ctx context.Context, vms []savedVM) error {
	bootstrapName := nodeDisplayName(d.Name, clustertypes.ControlPlaneRole, 1)
	for i, vm := range vms {
		if vm.DisplayName == bootstrapName {
			vms = append(slices.Delete(vms, i, i+1), vm)
			break
		}
	}

	log.Infof("OdaInfra: deleting %d AppVMs sequentially", len(vms))
	var clusterID string
	if d.Result != nil {
		clusterID = d.Result.OcneClusterID
	}

	var remaining []savedVM
	registrationChecked := false
	deleted := make(map[string]bool)

	for _, vm := range vms {
		if err := ctx.Err(); err != nil {
			return err
		}
		vmCtx, cancel := context.WithTimeout(ctx, deleteTimeout)
		err := deleteAndMonitor(vmCtx, d.api, vm)
		cancel()
		if err != nil {
			return fmt.Errorf("delete %s (%s): %w", vm.DisplayName, vm.ID, err)
		}

		if clusterID != "" {
			deleted[vm.ID] = true
			pending, err := d.removeDeletedVMsFromRegistration(ctx, clusterID, deleted)
			if err != nil && !errors.Is(err, errNotFound) {
				return err
			}
			registrationChecked = err == nil
			if registrationChecked {
				remaining = pending
			}
		}
	}

	for _, vm := range remaining {
		if !deleted[vm.ID] {
			return fmt.Errorf("odainfra: cleanup incomplete for registered AppVM %s", vm.ID)
		}
	}
	if registrationChecked {
		return d.deleteClusterRegistration(ctx, clusterID)
	}

	return nil
}

func (d *OdaInfraDriver) deleteClusterRegistration(ctx context.Context, clusterID string) error {
	ctx, cancel := context.WithTimeout(ctx, clusterRegistrationTimeout)
	defer cancel()

	if err := d.api.DeleteOcneCluster(ctx, clusterID); err != nil && !errors.Is(err, errNotFound) {
		return fmt.Errorf("delete cluster registration: %w", err)
	}
	return nil
}

// removeDeletedVMsFromRegistration returns the registered VMs that still need confirmation.
func (d *OdaInfraDriver) removeDeletedVMsFromRegistration(ctx context.Context, clusterID string, deleted map[string]bool) ([]savedVM, error) {
	ctx, cancel := context.WithTimeout(ctx, clusterRegistrationTimeout)
	defer cancel()

	registration, err := d.api.GetOcneCluster(ctx, clusterID)
	if err != nil {
		return nil, fmt.Errorf("read cluster registration: %w", err)
	}

	wasDeleted := func(vm savedVM) bool { return deleted[vm.ID] }

	state := vmState{
		ControlPlaneNodes: slices.DeleteFunc(registration.ControlPlaneNodes, wasDeleted),
		WorkerNodes:       slices.DeleteFunc(registration.WorkerNodes, wasDeleted),
	}

	if len(state.ControlPlaneNodes) != len(registration.ControlPlaneNodes) || len(state.WorkerNodes) != len(registration.WorkerNodes) {
		if err := d.api.UpdateOcneCluster(ctx, clusterID, updateOcneClusterDetails{clusterNodeDetails: new(ocneClusterNodeDetails(state))}); err != nil {
			return nil, fmt.Errorf("update cluster registration: %w", err)
		}
	}

	return state.vms(), nil
}

// deleteAndMonitor requests deletion of one VM and waits until it is gone.
func deleteAndMonitor(ctx context.Context, api ProvisioningAPI, vm savedVM) error {
	log.Infof("OdaInfra: %s : Deleting", vm.DisplayName)
	isDeleted := func(ctx context.Context) (bool, error) {
		current, err := api.GetVM(ctx, vm.ID)
		if errors.Is(err, errNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return current.LifecycleState == "DELETED", nil
	}
	if err := api.DeleteVM(ctx, vm.ID); err != nil {
		if errors.Is(err, errNotFound) {
			return nil
		}
		var serviceErr common.ServiceError
		if !errors.As(err, &serviceErr) || serviceErr.GetHTTPStatusCode() != http.StatusConflict {
			return err
		}

		current, lookupErr := api.GetVM(ctx, vm.ID)
		switch {
		case errors.Is(lookupErr, errNotFound):
			return nil
		case lookupErr != nil:
			return err
		case current.LifecycleState == "DELETED":
			return nil
		case current.LifecycleState != "DELETING":
			return err
		}
	}

	// Poll immediately, then wait 10 seconds between completed requests.
	delay := wait.Backoff{Duration: 10 * time.Second}.DelayFunc()
	return delay.Until(ctx, true, true, isDeleted)
}
