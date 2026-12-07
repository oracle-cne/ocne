// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package odainfra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	igntypes "github.com/coreos/ignition/v2/config/v3_4/types"
	clustertypes "github.com/oracle-cne/ocne/pkg/cluster/types"
	conftypes "github.com/oracle-cne/ocne/pkg/config/types"
	"github.com/oracle-cne/ocne/pkg/constants"
	"github.com/oracle-cne/ocne/pkg/k8s"
	"github.com/oracle-cne/ocne/pkg/k8s/client"
	log "github.com/sirupsen/logrus"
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
}

// ProvisionResult is returned even on partial failure. IDs and work-request IDs
// describe creation responses, not proof of Kubernetes bootstrap or readiness.
type ProvisionResult struct {
	KubeconfigPath string
	APIEndpoint    string
	VMs            []CreatedVM
}

// savedVM is one entry of the per-cluster file that delete reads.
type savedVM struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

const (
	deleteTimeout           = 15 * time.Minute
	vmTimeout               = 45 * time.Minute
	controlPlaneInitTimeout = 15 * time.Minute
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
	if err := d.provisionVM(ctx, plan, firstControlPlane, initIgnition, seen, true); err != nil {
		return fmt.Errorf("%s: %w", firstControlPlane.Name, err)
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
		if hostnames[hostname] || addresses[ip] {
			return nil, fmt.Errorf("node %s or IP %s is already present; vmNetworkIds must describe new, distinct VMs", hostname, ip)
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
		guest, err := buildGuestNetworkAndSSHIgnition(node)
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

		if err := d.provisionVM(ctx, plan, node, ignitionJSON, seen, false); err != nil {
			return fmt.Errorf("%s: %w", node.Name, err)
		}
	}
	return nil
}

func (d *OdaInfraDriver) provisionVM(ctx context.Context, plan *Plan, node Node, ignition []byte, seen map[string]bool, waitForInit bool) error {
	payload := buildPayload(plan, node, ignition)
	vmCtx, cancel := context.WithTimeout(ctx, vmTimeout)
	defer cancel()

	// Record the VM even when creation or monitoring fails, so delete can clean up.
	err := createAndMonitor(vmCtx, d.api, payload, d.Result, seen)
	d.recordVMs()
	if err != nil {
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
	log.Infof("OdaInfra: monitoring %s (%s)", vm.DisplayName, vm.ID)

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
			log.Infof("OdaInfra: %s (%s): %s", vm.DisplayName, vm.ID, current.LifecycleState)
		}

		vm.LifecycleState = current.LifecycleState
		vm.LifecycleDetails = current.LifecycleDetails
		return vmReady(vm.VMInstance)
	})
}

func provisioningFailure(result *ProvisionResult, err error) (*ProvisionResult, error) {
	ids := make([]string, 0, len(result.VMs))
	for _, vm := range result.VMs {
		ids = append(ids, fmt.Sprintf("%s=%s (work request %s)", vm.DisplayName, vm.ID, vm.WorkRequestID))
	}

	if len(ids) > 0 {
		err = fmt.Errorf("%w; tracked creation requests: %s", err, strings.Join(ids, ", "))
	}

	return result, fmt.Errorf("odainfra: provisioning failed: %w", err)
}

// createAndMonitor creates one VM and waits for ACTIVE within the caller's deadline.
func createAndMonitor(ctx context.Context, api ProvisioningAPI, payload CreateVMInstancePayload,
	result *ProvisionResult, seen map[string]bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	log.Infof("OdaInfra: creating %s", payload.DisplayName)
	created, createErr := api.CreateVM(ctx, payload)
	created.DisplayName = payload.DisplayName

	if created.ID != "" || created.WorkRequestID != "" {
		result.VMs = append(result.VMs, created)
		log.Infof("OdaInfra: %s creation response: VM %q (work request %s)", created.DisplayName, created.ID, created.WorkRequestID)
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
	// Fail immediately when POST itself reports a terminal failure. Empty POST
	// states are allowed because the following GET confirms the actual state.
	if created.LifecycleState != "" {
		if _, err := vmReady(created.VMInstance); err != nil {
			return err
		}
	}

	// Do not start another VM until this asynchronous creation is ACTIVE.
	if err := monitorVM(ctx, api, &result.VMs[len(result.VMs)-1]); err != nil {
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

// vmStatePath is the per-cluster file listing every AppVM that start and join
// created. Upstream ocne never reads it, so it is safe next to the shared cache.
func vmStatePath(clusterName string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, constants.UserConfigDir, fmt.Sprintf("odainfra-%s.json", clusterName)), nil
}

func readVMState(path string) ([]savedVM, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var vms []savedVM
	return vms, json.Unmarshal(raw, &vms)
}

// recordVMs saves the VMs created so far, so delete can find them later.
func (d *OdaInfraDriver) recordVMs() {
	if err := d.saveVMs(); err != nil {
		log.WithError(err).Warn("OdaInfra: could not record AppVM IDs; delete will not find them")
	}
}

// saveVMs appends VMs created by this run to the state file, skipping known IDs.
func (d *OdaInfraDriver) saveVMs() error {
	vms, err := readVMState(d.vmStatePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	known := map[string]bool{}
	for _, vm := range vms {
		known[vm.ID] = true
	}
	for _, vm := range d.Result.VMs {
		if vm.ID != "" && !known[vm.ID] {
			vms = append(vms, savedVM{ID: vm.ID, DisplayName: vm.DisplayName})
		}
	}
	raw, err := json.MarshalIndent(vms, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.vmStatePath), 0700); err != nil {
		return err
	}
	return os.WriteFile(d.vmStatePath, raw, 0600)
}

// deleteVMs deletes each VM in order and waits for it to disappear. Each VM
// gets its own 15-minute deadline; the first VM that is still present after
// that fails the delete.
func (d *OdaInfraDriver) deleteVMs(ctx context.Context, vms []savedVM) error {
	log.Infof("OdaInfra: deleting %d AppVMs sequentially", len(vms))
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
	}
	return nil
}

// deleteAndMonitor requests deletion of one VM and waits until it is gone.
func deleteAndMonitor(ctx context.Context, api ProvisioningAPI, vm savedVM) error {
	log.Infof("OdaInfra: deleting %s (%s)", vm.DisplayName, vm.ID)
	if err := api.DeleteVM(ctx, vm.ID); err != nil {
		if errors.Is(err, errNotFound) {
			return nil
		}
		return err
	}

	// Poll immediately, then wait 10 seconds between completed requests.
	delay := wait.Backoff{Duration: 10 * time.Second}.DelayFunc()
	return delay.Until(ctx, true, true, func(ctx context.Context) (bool, error) {
		current, err := api.GetVM(ctx, vm.ID)
		if errors.Is(err, errNotFound) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		return current.LifecycleState == "DELETED", nil
	})
}
