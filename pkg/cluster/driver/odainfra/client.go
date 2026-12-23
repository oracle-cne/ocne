// Copyright (c) 2026, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package odainfra

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oracle-cne/ocne/pkg/config/types"
	"github.com/oracle-cne/ocne/pkg/constants"
	"github.com/oracle/oci-go-sdk/v65/common"
	log "github.com/sirupsen/logrus"
)

type dataCCRequest struct {
	operationName string
	method        string
	path          string
	query         url.Values
	body          []byte
	token         string
	readBody      bool
}

type dataCCRequestFields struct {
	ContentType   string        `contributesTo:"header" name:"Content-Type"`
	OpcRetryToken *string       `contributesTo:"header" name:"opc-retry-token"`
	Body          io.ReadCloser `mandatory:"false" contributesTo:"body" encoding:"binary"`
}

type dataCCResponse struct {
	RawResponse *http.Response
	Body        json.RawMessage `presentIn:"body"`
}

type ocneClusterDetails struct {
	CompartmentID     string `json:"compartmentId,omitempty"`
	ProviderType      string `json:"providerType,omitempty"`
	DisplayName       string `json:"displayName,omitempty"`
	KubernetesVersion string `json:"kubernetesVersion,omitempty"`
	ConsoleURL        string `json:"consoleUrl,omitempty"`
	clusterNodeDetails
}

type clusterNodeDetails struct {
	ControlPlaneNodeCount int       `json:"controlPlaneNodeCount"`
	WorkerNodeCount       int       `json:"workerNodeCount"`
	ControlPlaneNodes     []savedVM `json:"controlPlaneNodes"`
	WorkerNodes           []savedVM `json:"workerNodes"`
}

type updateOcneClusterDetails struct {
	*clusterNodeDetails
	ConsoleURL string `json:"consoleUrl,omitempty"`
}

type createOcneClusterResponse struct {
	ocneClusterDetails
	ID             string                    `json:"id"`
	LifecycleState string                    `json:"lifecycleState"`
	TimeCreated    string                    `json:"timeCreated"`
	TimeUpdated    string                    `json:"timeUpdated"`
	FreeformTags   map[string]string         `json:"freeformTags,omitempty"`
	DefinedTags    map[string]map[string]any `json:"definedTags,omitempty"`
	SystemTags     map[string]map[string]any `json:"systemTags,omitempty"`
}

func (r dataCCRequest) HTTPRequest(method, path string, _ *common.OCIReadSeekCloser, extraHeaders map[string]string) (http.Request, error) {
	fields := dataCCRequestFields{ContentType: "application/json"}

	if r.body != nil {
		// Pass the already-marshaled JSON through unchanged.
		fields.Body = io.NopCloser(bytes.NewReader(r.body))
	}

	if r.token != "" {
		fields.OpcRetryToken = &r.token
	}

	req, err := common.MakeDefaultHTTPRequestWithTaggedStructAndExtraHeaders(method, path, fields, extraHeaders)
	if err != nil {
		return http.Request{}, err
	}

	req.URL.RawQuery = r.query.Encode()

	return req, nil
}

func (dataCCRequest) BinaryRequestBody() (*common.OCIReadSeekCloser, bool) { return nil, false }

func (dataCCRequest) RetryPolicy() *common.RetryPolicy { return nil }

func (r dataCCResponse) HTTPResponse() *http.Response { return r.RawResponse }

var errNotFound = errors.New("not found")

// Client performs signed requests against the regional DataCC API.
// The endpoint comes from odainfra configuration or OCI region metadata.
type Client struct {
	baseClient common.BaseClient
}

// Endpoint rejects unknown realms instead of using the SDK's default realm fallback.
func Endpoint(regionName string) (string, error) {
	region := common.StringToRegion(regionName)
	if _, err := region.RealmID(); err != nil {
		return "", fmt.Errorf("odainfra: cannot resolve realm for region %q: %w", regionName, err)
	}
	return region.EndpointForTemplate("datacc", "https://datacc.{region}.ocp.{secondLevelDomain}"), nil
}

func NewClient(provider common.ConfigurationProvider, serviceEndpoint string) (*Client, error) {
	if provider == nil {
		return nil, fmt.Errorf("odainfra: OCI configuration provider is required")
	}
	endpoint, err := resolveServiceEndpoint(provider, serviceEndpoint)
	if err != nil {
		return nil, err
	}
	baseClient := common.DefaultBaseClientWithSigner(common.DefaultRequestSigner(provider))
	host := url.URL{Scheme: endpoint.Scheme, Host: endpoint.Host}
	baseClient.Host = host.String()
	baseClient.BasePath = "20251101"
	if endpoint.Path != "" {
		baseClient.Interceptor = func(req *http.Request) error {
			// Copy the URL so a 401 replay starts with the SDK's prepended path.
			requestURL := *req.URL
			requestURL.RawPath = endpoint.EscapedPath() + req.URL.EscapedPath()
			requestURL.Path = endpoint.Path + req.URL.Path
			req.URL = &requestURL
			return nil
		}
	}

	baseClient.HTTPClient = &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return fmt.Errorf("odainfra: unexpected API redirect")
		},
	}

	return &Client{baseClient: baseClient}, nil
}

func resolveServiceEndpoint(provider common.ConfigurationProvider, serviceEndpoint string) (*url.URL, error) {
	endpoint := strings.TrimSpace(serviceEndpoint)
	if endpoint != "" {
		parsed, err := url.Parse(strings.TrimRight(endpoint, "/"))
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
			return nil, fmt.Errorf("odainfra: serviceEndpoint must be an HTTP(S) URL: no user, query or fragment")
		}
		return parsed, nil
	}
	region, err := provider.Region()
	if err != nil {
		return nil, fmt.Errorf("odainfra: read OCI profile region: %w", err)
	}
	endpoint, err = Endpoint(region)
	if err != nil {
		return nil, err
	}
	return url.Parse(endpoint)
}

// NewProfileClient loads the configured profile from the standard OCI config file.
func NewProfileClient(config types.OdaInfraProvider) (*Client, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(home, ".oci", "config")
	profile := config.Profile
	if profile == "" {
		profile = constants.OciDefaultProfile
	}
	var provider common.ConfigurationProvider
	switch config.Auth {
	case "", "api_key":
		provider, err = common.ConfigurationProviderFromFileWithProfile(configPath, profile, "")
	case "security_token":
		provider, err = common.ConfigurationProviderForSessionTokenWithProfile(configPath, profile, "")
	default:
		return nil, fmt.Errorf("odainfra: unsupported providers.odainfra.auth %q; use api_key or security_token", config.Auth)
	}
	if err != nil {
		return nil, fmt.Errorf("odainfra: load OCI profile %s: %w", profile, err)
	}
	if config.Auth != "security_token" {
		// The SDK's file provider can otherwise fall back to a session token, even when auth is set to api_key.
		user, err := provider.UserOCID()
		if err != nil {
			return nil, fmt.Errorf("odainfra: load API key user for OCI profile %s: %w", profile, err)
		}
		if user == "" {
			return nil, fmt.Errorf("odainfra: OCI profile %s requires a user for api_key auth", profile)
		}
	}
	return NewClient(provider, config.ServiceEndpoint)
}

func (c *Client) get(ctx context.Context, operationName, path string, query url.Values, out any) (http.Header, error) {
	return c.request(ctx, operationName, http.MethodGet, path, query, nil, out)
}

func (c *Client) request(ctx context.Context, operationName, method, path string, query url.Values, body []byte, out any) (http.Header, error) {
	var token string
	if method == http.MethodPost {
		token = common.RetryToken()
	}

	request := dataCCRequest{
		operationName: operationName,
		method:        method,
		path:          path,
		query:         query,
		body:          body,
		token:         token,
		readBody:      out != nil,
	}
	result, err := common.Retry(ctx, request, c.callDataCC, common.DefaultRetryPolicy())
	response, _ := result.(dataCCResponse)
	var headers http.Header
	if response.RawResponse != nil {
		headers = response.RawResponse.Header
		if response.RawResponse.StatusCode == http.StatusNotFound {
			return headers, fmt.Errorf("odainfra: %s %s: %w (request ID %s)", method, path, errNotFound, headers.Get("opc-request-id"))
		}
	}

	if err != nil {
		return headers, fmt.Errorf("odainfra: %s %s: %w", method, path, err)
	}

	if out == nil {
		return headers, nil
	}
	if err := json.Unmarshal(response.Body, out); err != nil {
		return headers, fmt.Errorf("odainfra: decode %s %s: %w", method, path, err)
	}

	return headers, nil
}

// callDataCC sends one attempt for any of the raw DataCC operations.
func (c *Client) callDataCC(ctx context.Context, request common.OCIRequest, body *common.OCIReadSeekCloser, extraHeaders map[string]string) (common.OCIResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw := request.(dataCCRequest)
	req, err := raw.HTTPRequest(raw.method, raw.path, body, extraHeaders)
	if err != nil {
		return nil, err
	}
	httpResponse, err := c.baseClient.CallWithServiceAndOperationName(ctx, &req, "baseinfra", raw.operationName)
	defer common.CloseBodyIfValid(httpResponse)
	response := dataCCResponse{RawResponse: httpResponse}
	if err != nil {
		return response, common.PostProcessServiceError(err, "Baseinfra", raw.operationName, "")
	}

	if status := httpResponse.StatusCode; status < 200 || status >= 300 {
		return response, fmt.Errorf("unexpected HTTP %d (request ID %s)", status, httpResponse.Header.Get("opc-request-id"))
	}
	if raw.readBody {
		// Keep the body on the attempt result until common.Retry returns.
		err = common.UnmarshalResponse(httpResponse, &response)
	}
	return response, err
}

func (c *Client) ListImages(ctx context.Context, compartmentID string) ([]Image, error) {
	query := url.Values{"compartmentId": {compartmentID}}
	var images []Image
	for {
		var collection struct {
			Items []Image `json:"items"`
		}
		headers, err := c.get(ctx, "ListInstanceImages", "/instanceImages", query, &collection)
		if err != nil {
			return nil, err
		}
		images = append(images, collection.Items...)

		nextPage := headers.Get("opc-next-page")
		if nextPage == "" {
			return images, nil
		}
		query.Set("page", nextPage)
	}
}

func (c *Client) GetNetwork(ctx context.Context, id string) (VMClusterNetwork, error) {
	if id == "" || strings.ContainsAny(id, "/?#") {
		return VMClusterNetwork{}, fmt.Errorf("odainfra: invalid vmNetworkId")
	}

	var network VMClusterNetwork

	_, err := c.get(ctx, "GetVmClusterNetwork", "/vmClusterNetworks/"+url.PathEscape(id), nil, &network)
	if err == nil && network.ID != id {
		err = fmt.Errorf("odainfra: returned network id %q does not match %q", network.ID, id)
	}

	return network, err
}

// CreateVM requires a VmInstance response with an ID for monitoring.
// All attempts for one create share a retry token.
func (c *Client) CreateVM(ctx context.Context, payload CreateVMInstancePayload) (CreatedVM, error) {
	var created CreatedVM

	if payload.IgnitionConfig == "" {
		return created, fmt.Errorf("odainfra: ignitionConfig is required")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return created, err
	}

	headers, err := c.request(ctx, "CreateVmInstance", http.MethodPost, "/vmInstances", nil, body, &created.VMInstance)
	created.WorkRequestID = headers.Get("opc-work-request-id")

	log.WithFields(log.Fields{"displayName": payload.DisplayName, "vmId": created.ID, "workRequestId": created.WorkRequestID, "lifecycleState": created.LifecycleState}).Debug("OdaInfra: decoded AppVM creation response")
	if err == nil && created.ID == "" {
		err = fmt.Errorf("odainfra: CreateVmInstance returned no VM id (work request %s)", created.WorkRequestID)
	}

	return created, err
}

func (c *Client) GetVM(ctx context.Context, id string) (VMInstance, error) {
	var vm VMInstance

	if id == "" || strings.ContainsAny(id, "/?#") {
		return vm, fmt.Errorf("odainfra: invalid vmInstanceId")
	}

	_, err := c.get(ctx, "GetVmInstance", "/vmInstances/"+url.PathEscape(id), nil, &vm)
	if err == nil && vm.ID != id {
		err = fmt.Errorf("odainfra: returned VM id %q does not match %q", vm.ID, id)
	}

	return vm, err
}

// DeleteVM requests asynchronous deletion. A missing VM returns errNotFound.
func (c *Client) DeleteVM(ctx context.Context, id string) error {
	if id == "" || strings.ContainsAny(id, "/?#") {
		return fmt.Errorf("odainfra: invalid vmInstanceId")
	}
	_, err := c.request(ctx, "DeleteVmInstance", http.MethodDelete, "/vmInstances/"+url.PathEscape(id), nil, nil, nil)
	return err
}

// CreateOcneCluster registers the cluster in DataCC and returns its OCID.
func (c *Client) CreateOcneCluster(ctx context.Context, compartmentID string, state vmState) (string, error) {

	payload := ocneClusterDetails{clusterNodeDetails: ocneClusterNodeDetails(state)}
	payload.CompartmentID = compartmentID
	payload.ProviderType = "ODAINFRA"
	payload.DisplayName = state.DisplayName
	payload.KubernetesVersion = state.KubernetesVersion

	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	var registration createOcneClusterResponse
	query := url.Values{"isRegisterOnly": {"true"}}
	if _, err := c.request(ctx, "CreateOcneCluster", http.MethodPost, "/ocneClusters", query, body, &registration); err != nil {
		return "", err
	}
	if registration.ID == "" {
		return "", errors.New("odainfra: CreateOcneCluster returned no cluster id")
	}

	return registration.ID, nil
}

func (c *Client) GetOcneCluster(ctx context.Context, id string) (createOcneClusterResponse, error) {
	var registration createOcneClusterResponse
	path, err := ocneClusterPath(id)
	if err != nil {
		return registration, err
	}

	_, err = c.get(ctx, "GetOcneCluster", path, nil, &registration)
	if err == nil && registration.ID != id {
		err = fmt.Errorf("odainfra: returned OCNE cluster id %q does not match %q", registration.ID, id)
	}

	return registration, err
}

// UpdateOcneCluster updates the OCNE Cluster fields based on the supplied updateOcneClusterDetails.
func (c *Client) UpdateOcneCluster(ctx context.Context, id string, details updateOcneClusterDetails) error {
	path, err := ocneClusterPath(id)
	if err != nil {
		return err
	}

	body, err := json.Marshal(details)
	if err != nil {
		return err
	}

	_, err = c.request(ctx, "UpdateOcneCluster", http.MethodPut, path, nil, body, nil)
	return err
}

func ocneClusterNodeDetails(state vmState) clusterNodeDetails {
	return clusterNodeDetails{
		ControlPlaneNodeCount: len(state.ControlPlaneNodes),
		WorkerNodeCount:       len(state.WorkerNodes),
		ControlPlaneNodes:     append([]savedVM{}, state.ControlPlaneNodes...),
		WorkerNodes:           append([]savedVM{}, state.WorkerNodes...),
	}
}

func (c *Client) DeleteOcneCluster(ctx context.Context, id string) error {
	path, err := ocneClusterPath(id)
	if err != nil {
		return err
	}

	_, err = c.request(ctx, "DeleteOcneCluster", http.MethodDelete, path, nil, nil, nil)
	return err
}

func ocneClusterPath(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, "/?#") {
		return "", errors.New("odainfra: invalid ocneClusterId")
	}
	return "/ocneClusters/" + url.PathEscape(id), nil
}
