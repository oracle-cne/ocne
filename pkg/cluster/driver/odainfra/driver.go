// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package odainfra

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	igntypes "github.com/coreos/ignition/v2/config/v3_4/types"
	"github.com/oracle-cne/ocne/pkg/certificate"
	"github.com/oracle-cne/ocne/pkg/cluster/cache"
	"github.com/oracle-cne/ocne/pkg/cluster/driver"
	"github.com/oracle-cne/ocne/pkg/cluster/ignition"
	"github.com/oracle-cne/ocne/pkg/cluster/kubepki"
	"github.com/oracle-cne/ocne/pkg/cluster/types"
	conftypes "github.com/oracle-cne/ocne/pkg/config/types"
	"github.com/oracle-cne/ocne/pkg/constants"
	"github.com/oracle-cne/ocne/pkg/k8s"
	"github.com/oracle-cne/ocne/pkg/k8s/client"
	"github.com/oracle-cne/ocne/pkg/util"
	log "github.com/sirupsen/logrus"
)

const DriverName = constants.ProviderTypeOdaInfra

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

const customerInterface = "enp1s0"

func (bd *OdaInfraDriver) ignitionForNode(role types.NodeRole, join bool, joinToken string, caCertHashes []string, guest *igntypes.Config) ([]byte, error) {
	var ign *igntypes.Config
	var err error

	kubeAPIServerIP := bd.GetKubeAPIServerAddress()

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

	return false, false, bd.createVMs(ctx, plan, initIgn)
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
	cc.VirtualIp = ""
	if cc.KubeAPIServerBindPort == 0 {
		cc.KubeAPIServerBindPort = constants.KubeAPIServerBindPort
	}
	return nil
}

func (d *OdaInfraDriver) PostStart() error { return nil }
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
func (d *OdaInfraDriver) ShouldAssignNodeIP() bool       { return false }
func (d *OdaInfraDriver) PostInstallHelpStanza() string {
	return fmt.Sprintf("Use kubectl --kubeconfig %s to access the cluster. Additional nodes may still be joining.", d.GetKubeconfigPath())
}
func (d *OdaInfraDriver) Stop() error {
	return fmt.Errorf("odainfra: stopping AppVMs is not implemented")
}

// Delete removes every AppVM recorded for the cluster. A failure leaves the
// cluster in the cache, so delete can be retried.
func (d *OdaInfraDriver) Delete() error {
	vms, err := readVMState(d.vmStatePath)
	if err != nil {
		return fmt.Errorf("odainfra: read AppVM list %s: %w", d.vmStatePath, err)
	}

	if err := d.deleteVMs(context.Background(), vms); err != nil {
		return err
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plan, err := joinDriver.prepareJoin(ctx, role)
	if err != nil || len(plan.Nodes) == 0 {
		return err
	}

	if err := ctx.Err(); err != nil {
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
	apiIP, _, _ := net.ParseCIDR(plan.Nodes[0].Network.Address)
	bd.Result.APIEndpoint = net.JoinHostPort(apiIP.String(), strconv.Itoa(int(bd.Config.KubeAPIServerBindPort)))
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
