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
		// Add the override's path before the SDK signs the request.
		baseClient.Interceptor = func(req *http.Request) error {
			req.URL.RawPath = endpoint.EscapedPath() + req.URL.EscapedPath()
			req.URL.Path = endpoint.Path + req.URL.Path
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
			return nil, fmt.Errorf("odainfra: serviceEndpoint must be an absolute HTTP(S) service URL without credentials, query or fragment")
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

func (c *Client) get(ctx context.Context, path string, query url.Values, out any) (http.Header, error) {
	return c.request(ctx, http.MethodGet, path, query, nil, out)
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, body io.Reader, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, "/"+c.baseClient.BasePath+path, body)
	if err != nil {
		return nil, err
	}

	req.URL.RawQuery = query.Encode()
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	// CallWithDetails sends one request, including when using a session token.
	response, err := c.baseClient.CallWithDetails(ctx, req, common.ClientCallDetails{Signer: c.baseClient.Signer})
	var headers http.Header
	if response != nil {
		defer response.Body.Close()
		headers = response.Header
	}

	if err != nil {
		return headers, fmt.Errorf("odainfra: %s %s: %w", method, path, err)
	}

	// DataCC GETs return 200. VM creation can also return 201. Deletion is
	// accepted asynchronously and returns no body.
	success := response.StatusCode == http.StatusOK || (method == http.MethodPost && response.StatusCode == http.StatusCreated) ||
		(method == http.MethodDelete && (response.StatusCode == http.StatusAccepted || response.StatusCode == http.StatusNoContent))
	if response.StatusCode == http.StatusNotFound {
		return headers, fmt.Errorf("odainfra: %s %s: %w (request ID %s)", method, path, errNotFound, headers.Get("opc-request-id"))
	}
	if !success {
		return headers, fmt.Errorf("odainfra: %s %s: unexpected HTTP %d (request ID %s)", method, path, response.StatusCode, headers.Get("opc-request-id"))
	}
	if out == nil {
		return headers, nil
	}
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		return headers, fmt.Errorf("odainfra: decode %s %s: %w", method, path, err)
	}

	return headers, nil
}

func (c *Client) ListImages(ctx context.Context, compartmentID string) ([]Image, error) {
	query := url.Values{"compartmentId": {compartmentID}}
	var images []Image
	for {
		var collection struct {
			Items []Image `json:"items"`
		}
		headers, err := c.get(ctx, "/instanceImages", query, &collection)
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

	_, err := c.get(ctx, "/vmClusterNetworks/"+url.PathEscape(id), nil, &network)
	if err == nil && network.ID != id {
		err = fmt.Errorf("odainfra: returned network id %q does not match %q", network.ID, id)
	}

	return network, err
}

// CreateVM accepts the documented 201 and the 200 observed from deployed DataCC
// endpoints, each with a VmInstance body. An ID is required for monitoring.
// Failed requests are never retried here.
func (c *Client) CreateVM(ctx context.Context, payload CreateVMInstancePayload) (CreatedVM, error) {
	var created CreatedVM

	if payload.IgnitionConfig == "" {
		return created, fmt.Errorf("odainfra: ignitionConfig is required")
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return created, err
	}

	headers, err := c.request(ctx, http.MethodPost, "/vmInstances", nil, bytes.NewReader(body), &created.VMInstance)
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

	_, err := c.get(ctx, "/vmInstances/"+url.PathEscape(id), nil, &vm)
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
	_, err := c.request(ctx, http.MethodDelete, "/vmInstances/"+url.PathEscape(id), nil, nil, nil)
	return err
}
