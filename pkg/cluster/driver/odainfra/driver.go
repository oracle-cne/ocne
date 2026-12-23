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
	"github.com/oracle-cne/ocne/pkg/catalog"
	"github.com/oracle-cne/ocne/pkg/catalog/embedded"
	"github.com/oracle-cne/ocne/pkg/certificate"
	"github.com/oracle-cne/ocne/pkg/cluster/cache"
	"github.com/oracle-cne/ocne/pkg/cluster/driver"
	"github.com/oracle-cne/ocne/pkg/cluster/ignition"
	"github.com/oracle-cne/ocne/pkg/cluster/kubepki"
	"github.com/oracle-cne/ocne/pkg/cluster/types"
	"github.com/oracle-cne/ocne/pkg/commands/application/install"
	conftypes "github.com/oracle-cne/ocne/pkg/config/types"
	"github.com/oracle-cne/ocne/pkg/constants"
	"github.com/oracle-cne/ocne/pkg/k8s"
	"github.com/oracle-cne/ocne/pkg/k8s/client"
	"github.com/oracle-cne/ocne/pkg/util"
	log "github.com/sirupsen/logrus"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

const DriverName = constants.ProviderTypeOdaInfra

const customerInterface = "eth0"

type OdaInfraDriver struct {
	Name                 string
	Config               *conftypes.ClusterConfig
	api                  ProvisioningAPI
	vmStatePath          string
	Result               *ProvisionResult
	KubeconfigPath       string
	PKIInfo              *kubepki.PKIInfo
	UploadCertificateKey string
}

var _ driver.ClusterDriver = (*OdaInfraDriver)(nil)

func CreateDriver(config *conftypes.Config, clusterConfig *conftypes.ClusterConfig) (driver.ClusterDriver, error) {

	kubeconfigPath, err := client.GetKubeconfigPath(fmt.Sprintf("kubeconfig.%s", clusterConfig.Name))
	if err != nil {
		return nil, err
	}

	uploadCertificateKey, err := util.CreateUploadCertificateKey()
	if err != nil {
		return nil, err
	}

	statePath, err := vmStatePath(clusterConfig.Name)
	if err != nil {
		return nil, err
	}

	api, err := NewProfileClient(clusterConfig.Providers.OdaInfra)
	if err != nil {
		return nil, err
	}

	return &OdaInfraDriver{
		Name:                 clusterConfig.Name,
		Config:               clusterConfig,
		api:                  api,
		vmStatePath:          statePath,
		KubeconfigPath:       kubeconfigPath,
		UploadCertificateKey: uploadCertificateKey,
	}, nil
}

func (bd *OdaInfraDriver) ignitionForNode(role types.NodeRole, join bool, joinToken string, caCertHashes []string, guest *igntypes.Config) ([]byte, error) {
	var ign *igntypes.Config
	var err error

	kubeAPIServerIP := bd.GetKubeAPIServerAddress()
	// Set the internalLB boolean to true if the VirtualIp field has been passed or is set for the 
	// cluster.
	// Adding this InternalLB boolean as true when generating the control plane ignition, adds the 
	// keepalived service unit to the generated ignition.
	internalLB := bd.Config.VirtualIp != ""

	if !join {
		if bd.PKIInfo == nil {
			return nil, fmt.Errorf("initialize PKI before generating control-plane Ignition")
		}
		// If a cluster is being initialized, then the CA certificate
		// and key need to be passed in to the new instance.
		caCert, err := os.ReadFile(bd.PKIInfo.CACertPath)
		if err != nil {
			return nil, err
		}
		caKey, err := os.ReadFile(bd.PKIInfo.CAKeyPath)
		if err != nil {
			return nil, err
		}

		expectingWorkerNodes := bd.Config.WorkerNodes > 0
		ign, err = ignition.InitializeCluster(&ignition.ClusterInit{
			OsTag:                bd.Config.OsTag,
			OsRegistry:           bd.Config.OsRegistry,
			KubeAPIServerIP:      kubeAPIServerIP,
			InternalLB:           internalLB,
			KubeAPIBindPort:      bd.Config.KubeAPIServerBindPort,
			KubeAPIBindPortAlt:   bd.Config.KubeAPIServerBindPortAlt,
			Proxy:                bd.Config.Proxy,
			KubeAPIExtraSans:     []string{},
			KubePKICert:          string(caCert),
			KubePKIKey:           string(caKey),
			ServiceSubnet:        bd.Config.ServiceSubnet,
			PodSubnet:            bd.Config.PodSubnet,
			ExpectingWorkerNodes: expectingWorkerNodes,
			ProxyMode:            bd.Config.KubeProxyMode,
			ImageRegistry:        bd.Config.Registry,
			NetInterface:         customerInterface,
			UploadCertificateKey: bd.UploadCertificateKey,
			KubeVersion:          bd.Config.KubeVersion,
			TLSCipherSuites:      bd.Config.CipherSuites,
		})
	} else {
		ign, err = ignition.JoinCluster(&ignition.ClusterJoin{
			Role:                 role,
			OsTag:                bd.Config.OsTag,
			OsRegistry:           bd.Config.OsRegistry,
			KubeAPIServerIP:      kubeAPIServerIP,
			InternalLB:           internalLB,
			JoinToken:            joinToken,
			KubePKICertHashes:    caCertHashes,
			ImageRegistry:        bd.Config.Registry,
			KubeAPIBindPort:      bd.Config.KubeAPIServerBindPort,
			KubeAPIBindPortAlt:   bd.Config.KubeAPIServerBindPortAlt,
			Proxy:                bd.Config.Proxy,
			ProxyMode:            bd.Config.KubeProxyMode,
			NetInterface:         customerInterface,
			UploadCertificateKey: bd.UploadCertificateKey,
			TLSCipherSuites:      bd.Config.CipherSuites,
		})
	}

	if err != nil {
		return nil, err
	}

	// The appvm-intf-rename.service renames the VM interface to the value which keepalived expects. 
	// We are adding a drop-in to the keepalived service to ensure it always runs after the 
	// appvm-intf-rename has renamed the interface.
	if role == types.ControlPlaneRole && internalLB {
		ign = ignition.AddUnit(ign, &igntypes.Unit{
			Name: ignition.KeepalivedServiceName,
			Dropins: []igntypes.Dropin{{
				Name:     "appvm-interface.conf",
				Contents: util.StrPtr("[Unit]\nRequires=appvm-intf-rename.service\nAfter=appvm-intf-rename.service\n"),
			}},
		})
	}

	// Respect any proxy configuration that may be defined
	proxy, err := ignition.Proxy(&bd.Config.Proxy, kubeAPIServerIP, bd.Config.ServiceSubnet, bd.Config.PodSubnet)
	if err != nil {
		return nil, err
	}

	ign = ignition.Merge(ign, proxy)

	if guest != nil {
		ign = ignition.Merge(ign, guest)
	}

	// Add any additional configuration
	if bd.Config.ExtraIgnition != "" {
		ei := bd.Config.ExtraIgnition
		if !filepath.IsAbs(ei) {
			ei, err = filepath.Abs(filepath.Join(bd.Config.WorkingDirectory, ei))
			if err != nil {
				return nil, err
			}
		}
		fromExtra, err := ignition.FromPath(ei)
		if err != nil {
			return nil, err
		}
		ign = ignition.Merge(ign, fromExtra)
	}
	if bd.Config.ExtraIgnitionInline != "" {
		fromExtra, err := ignition.FromString(bd.Config.ExtraIgnitionInline)
		if err != nil {
			return nil, err
		}
		ign = ignition.Merge(ign, fromExtra)
	}

	return ignition.MarshalIgnition(ign)
}

func (bd *OdaInfraDriver) clusterInit(guest *igntypes.Config) ([]byte, error) {
	if err := reserveKubeconfig(bd.KubeconfigPath); err != nil {
		return nil, err
	}
	var pkiInfo *kubepki.PKIInfo
	complete := false
	defer func() {
		if !complete {
			cleanupClusterInit(bd.KubeconfigPath, pkiInfo)
		}
	}()

	// Generate the Kubernetes certificates and the admin kubeconfig.
	info := bd.Config.CertificateInformation
	certOptions := certificate.CertOptions{
		Country: info.Country,
		Org:     info.Org,
		OrgUnit: info.OrgUnit,
		State:   info.State,
	}
	pkiInfo, err := kubepki.GeneratePKI(certOptions,
		kubepki.KubeconfigRequest{
			Path:           bd.KubeconfigPath,
			Host:           bd.GetKubeAPIServerAddress(),
			Port:           bd.Config.KubeAPIServerBindPort,
			ServiceSubnets: strings.Split(bd.Config.ServiceSubnet, ","),
		},
	)
	if err != nil {
		return nil, err
	}
	bd.PKIInfo = pkiInfo

	initIgn, err := bd.ignitionForNode(types.ControlPlaneRole, false, "", nil, guest)
	if err != nil {
		return nil, err
	}

	if err := validateIgnition(initIgn); err != nil {
		return nil, err
	}
	complete = true
	return initIgn, nil
}

func (bd *OdaInfraDriver) Start() (wasRunning, skipInstall bool, err error) {
	// The shared start code adds a cluster to the cache only after Start
	// succeeds, so a cached cluster already exists and cannot be resumed.
	clusterCache, err := cache.GetCache()
	if err != nil {
		return false, false, err
	}
	if clusterCache.Get(bd.Name) != nil {
		return false, false, fmt.Errorf("OdaInfra cluster %s is already in the local cache; resume is not implemented", bd.Name)
	}

	// Keep the kubeconfig path and API endpoint for the caller, along with VM
	// creation responses that can identify resources after a partial failure.
	bd.Result = &ProvisionResult{KubeconfigPath: bd.KubeconfigPath}

	// Include tracked VM and work request IDs so operators can find resources
	// that may still exist after a partial provisioning failure.
	defer func() {
		if err != nil {
			_, err = provisioningFailure(bd.Result, err)
		}
	}()

	if err := bd.validateClusterConfig(); err != nil {
		return false, false, err
	}

	// A local file alone does not prove that a partially provisioned cluster
	// is running. Protect it rather than overwrite credentials or create VMs.
	if _, err := os.Stat(bd.KubeconfigPath); err == nil {
		return false, false, fmt.Errorf("odainfra: kubeconfig %s already exists; automatic resume is not implemented", bd.KubeconfigPath)
	}

	ctx := context.Background()

	plan, err := resolve(ctx, bd.Config, bd.api)
	if err != nil {
		return false, false, err
	}

	bd.setBootstrapAPIEndpoint(plan)

	guest, err := buildGuestIgnition(plan.Nodes[0])
	if err != nil {
		return false, false, err
	}

	log.Debug("OdaInfra: generating initialization materials")

	initIgn, err := bd.clusterInit(guest)
	if err != nil {
		return false, false, err
	}

	if err := bd.createVMs(ctx, plan, initIgn); err != nil {
		return false, false, err
	}

	// Publish the AppVM state one last time, just before the common ocne code
	// takes over. The local file is kept if this fails.
	if err := bd.pushVMState(); err != nil {
		return false, false, err
	}
	os.Remove(bd.vmStatePath)
	return false, false, nil
}

func (d *OdaInfraDriver) validateClusterConfig() error {

	if d.api == nil {
		return fmt.Errorf("odainfra: provisioning API is required")
	}
	if err := Validate(d.Config); err != nil {
		return err
	}
	cc := d.Config
	if filepath.Base(cc.Name) != cc.Name || cc.Name == "." || cc.Name == ".." {
		return fmt.Errorf("cluster name must be a single path component")
	}
	if cc.ControlPlaneNodes == 0 {
		return fmt.Errorf("odainfra: at least one control-plane node is required")
	}

	cc.LoadBalancer = ""
	if cc.KubeAPIServerBindPort == 0 {
		cc.KubeAPIServerBindPort = constants.KubeAPIServerBindPort
	}
	if cc.VirtualIp != "" {
		if cc.KubeAPIServerBindPortAlt == 0 {
			cc.KubeAPIServerBindPortAlt = constants.KubeAPIServerBindPortAlt
			if cc.KubeAPIServerBindPort == constants.KubeAPIServerBindPortAlt {
				cc.KubeAPIServerBindPortAlt = constants.KubeAPIServerBindPort
			}
		}
		if cc.KubeAPIServerBindPortAlt == cc.KubeAPIServerBindPort {
			return fmt.Errorf("odainfra: the VIP listener and API backend both use port %d; set kubeApiServerBindPortAlt to a different port", cc.KubeAPIServerBindPort)
		}
	}
	return nil
}

func (d *OdaInfraDriver) PostStart() error {
	if err := d.installHAMonitor(); err != nil {
		return err
	}
	return d.configureUINodePort()
}

func (d *OdaInfraDriver) installHAMonitor() error {
  // The HA monitor tells Keepalived which other control-plane nodes can take over
  // the virtual IP.
  
	if d.Config.VirtualIp == "" {
		return nil
	}
	// Fetching the embedded chart for the HAMonitor application.
	archive, err := embedded.GetChartAtVersion(constants.HAMonitorChart, constants.HAMonitorVersion)
	if err != nil {
		return err
	}
	chart, err := loader.LoadArchive(archive)
	if err != nil {
		return err
	}
	value, err := chartutil.Values(chart.Values).PathValue("keepalived.template")
	template, ok := value.(string)
	if err != nil || !ok || !strings.Contains(template, "interface IFACE") {
		return fmt.Errorf("odainfra: Unable to configure the internal load balancer for virtual IP %s", d.Config.VirtualIp)
	}
	return install.InstallApplications([]install.ApplicationDescription{{
		Application: &conftypes.Application{
			Name:      constants.HAMonitorChart,
			Namespace: constants.HAMonitorNamespace,
			Release:   constants.HAMonitorRelease,
			Version:   constants.HAMonitorVersion,
			Catalog:   catalog.InternalCatalog,
			Config: map[string]interface{}{
				"apiAddress": d.Config.VirtualIp,
				"apiPort":    d.Config.KubeAPIServerBindPort,
				// Updating the keepalived template with the interface name
				"keepalived": map[string]interface{}{"template": strings.Replace(template, "interface IFACE", "interface "+customerInterface, 1)},
			},
		},
	}}, d.GetKubeconfigPath(), false)
}

func (d *OdaInfraDriver) configureUINodePort() error {
	if d.Config.Headless {
		return nil
	}

	_, kubeClient, err := client.GetKubeClient(d.GetKubeconfigPath())
	if err != nil {
		return fmt.Errorf("odainfra: connect to Kubernetes to configure the UI NodePort: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	services := kubeClient.CoreV1().Services(constants.OCNESystemNamespace)
	patch := []byte(`{"spec":{"type":"NodePort"}}`)
	service, err := services.Patch(ctx, constants.UIServiceName, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		return fmt.Errorf("odainfra: configure the UI NodePort: %w", err)
	}
	for _, port := range service.Spec.Ports {
		if port.Name == "https" && port.NodePort != 0 {
			address := net.JoinHostPort(d.GetKubeAPIServerAddress(), strconv.Itoa(int(port.NodePort)))
			consoleURL := "https://" + address
			log.Infof("OdaInfra: UI NodePort URL %s", consoleURL)
			name := filepath.Base(d.vmStatePath)
			secret, err := kubeClient.CoreV1().Secrets(vmSecretNamespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("read Cluster state secret %s: %w", name, err)
			}
			var state vmState
			if err == nil && len(secret.Data[name]) > 0 {
				if err := json.Unmarshal(secret.Data[name], &state); err != nil {
					return fmt.Errorf("parse Cluster state secret %s: %w", name, err)
				}
			}
			if state.ClusterID == "" {
				log.Info("OdaInfra: skipping console URL update because no OCNE Cluster OCID exists for this cluster")
				return nil
			}
			updateCtx, cancelUpdate := context.WithTimeout(context.Background(), clusterRegistrationTimeout)
			defer cancelUpdate()
			return d.api.UpdateOcneCluster(updateCtx, state.ClusterID, updateOcneClusterDetails{ConsoleURL: consoleURL})
		}
	}
	return errors.New("odainfra: no HTTPS NodePort assigned to the UI Service")
}

func (d *OdaInfraDriver) Close() error {
	if d.PKIInfo != nil {
		return os.RemoveAll(d.PKIInfo.CertsDir)
	}
	return nil
}
func (d *OdaInfraDriver) GetKubeconfigPath() string {
	if d.Result != nil {
		return d.Result.KubeconfigPath
	}
	return d.KubeconfigPath
}
func (d *OdaInfraDriver) GetKubeAPIServerAddress() string {
	if d.Result == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(d.Result.APIEndpoint)
	if err != nil {
		return ""
	}
	return host
}

// DefaultCNIInterfaces lets Flannel select the interface for the VM's default route.
func (d *OdaInfraDriver) DefaultCNIInterfaces() []string { return nil }
func (d *OdaInfraDriver) ShouldAssignNodeIP() bool       { return d.Config.VirtualIp != "" }
func (d *OdaInfraDriver) PostInstallHelpStanza() string {
	return fmt.Sprintf("Use kubectl --kubeconfig %s to access the cluster. Additional nodes may still be joining.", d.GetKubeconfigPath())
}
func (d *OdaInfraDriver) Stop() error {
	return fmt.Errorf("odainfra: stopping AppVMs is not implemented")
}

// Delete cleans up the cluster in DataCC and removes its local state.
func (d *OdaInfraDriver) Delete() error {
	ctx := context.Background()
	// The cluster may already be unreachable, so fall back to the local list.
	_ = d.pullVMState()

	state, err := readVMState(d.vmStatePath)
	if err != nil {
		return fmt.Errorf("read AppVM state: %w", err)
	}
	d.Result = &ProvisionResult{OcneClusterID: state.ClusterID}

	// Include AppVMs recorded only in DataCC before building the deletion list.
	localCount := len(state.ControlPlaneNodes) + len(state.WorkerNodes)
	clusterID := state.ClusterID
	var lookupErr error
	if clusterID != "" {
		lookupCtx, cancel := context.WithTimeout(ctx, clusterRegistrationTimeout)
		lookupErr = d.mergeRegisteredVMs(lookupCtx, clusterID, &state)
		cancel()
		if lookupErr != nil && !errors.Is(lookupErr, errNotFound) {
			return fmt.Errorf("read cluster registration: %w", lookupErr)
		}
	}

	vms := state.vms()
	switch {
	case len(vms) > 0:
		// Save newly discovered OCIDs so a retry can use them if Kubernetes goes offline.
		if len(vms) > localCount {
			if err := writeVMState(d.vmStatePath, state); err != nil {
				return fmt.Errorf("save AppVM state: %w", err)
			}
		}
		if err := d.deleteVMs(ctx, vms); err != nil {
			return err
		}
	case clusterID == "":
		return fmt.Errorf("odainfra: no AppVMs are recorded for cluster %s", d.Name)
	case lookupErr == nil:
		// The registration exists and DataCC reported no AppVMs in its state.
		if err := d.deleteClusterRegistration(ctx, clusterID); err != nil {
			return err
		}
	}

	if err := os.Remove(d.vmStatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(d.KubeconfigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	log.Infof("OdaInfra: %s : Deleted", d.Name)
	return nil
}
func (d *OdaInfraDriver) Join(kubeconfigPath string, controlPlaneNodes, workerNodes int) error {
	d.Result = &ProvisionResult{}
	joinDriver := *d
	joinConfig := *d.Config
	joinDriver.Config = &joinConfig
	if err := joinDriver.validateJoinConfig(controlPlaneNodes, workerNodes); err != nil {
		return err
	}

	role := types.WorkerRole
	if controlPlaneNodes != 0 && workerNodes != 0 {
		return fmt.Errorf("OdaInfra cannot join worker and control-plane nodes at the same time")
	} else if controlPlaneNodes != 0 {
		role = types.ControlPlaneRole
	}

	if kubeconfigPath == "" {
		kubeconfigPath = d.KubeconfigPath
	}
	joinDriver.KubeconfigPath = kubeconfigPath
	d.Result.KubeconfigPath = kubeconfigPath

	ctx := context.Background()

	plan, err := joinDriver.prepareJoin(ctx, role)
	if err != nil || len(plan.Nodes) == 0 {
		return err
	}

	if err := joinDriver.pullVMState(); err != nil {
		return err
	}

	joinToken, err := k8s.CreateJoinToken(kubeconfigPath, false)
	if err != nil {
		return err
	}
	caCertHashes, err := k8s.CertHashesFromKubeconfig(kubeconfigPath)
	if err != nil {
		return err
	}

	err = joinDriver.provisionJoiningVMs(ctx, plan, 0, map[string]bool{}, joinToken, caCertHashes)
	// Publish one last time, even after a partial failure, so the cluster
	// records every VM created. The local file is kept if this fails.
	if pushErr := joinDriver.pushVMState(); pushErr != nil {
		if err == nil {
			err = pushErr
		} else {
			log.WithError(pushErr).Warn("OdaInfra: could not publish the AppVM state to the cluster")
		}
	} else {
		os.Remove(joinDriver.vmStatePath)
	}
	if err != nil {
		_, err = provisioningFailure(d.Result, fmt.Errorf("join: %w", err))
		return err
	}
	log.Infof("OdaInfra: all %d new AppVMs are ACTIVE; Kubernetes joins may still be completing", len(d.Result.VMs))
	return nil
}

func (d *OdaInfraDriver) Stage(string) (string, string, bool, error) {
	// Use OCNE's shared in-place staging on the existing AppVMs.
	return d.GetKubeconfigPath(), "", true, nil
}

func (bd *OdaInfraDriver) setBootstrapAPIEndpoint(plan *Plan) {
	// Start requires a control-plane node, and resolve validates the plan's addresses.
	host := bd.Config.VirtualIp
	if host == "" {
		host, _, _ = strings.Cut(plan.Nodes[0].Network.Address, "/")
	}
	bd.Result.APIEndpoint = net.JoinHostPort(host, strconv.Itoa(int(bd.Config.KubeAPIServerBindPort)))
}

// reserveKubeconfig creates a private file before GeneratePKI writes to it.
func reserveKubeconfig(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create kubeconfig %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		cleanupClusterInit(path, nil)
		return err
	}
	return nil
}

func cleanupClusterInit(kubeconfigPath string, pkiInfo *kubepki.PKIInfo) {
	os.Remove(kubeconfigPath)
	if pkiInfo != nil {
		os.RemoveAll(pkiInfo.CertsDir)
	}
}
