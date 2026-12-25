package environments

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

type cubeSandboxTemplateBuilder struct {
	http   buildHTTP
	apiURL string
	cfg    config.TemplateBuildConfig
}

type cubeSandboxBuildRef struct {
	TemplateID string `json:"template_id"`
	JobID      string `json:"job_id"`
}

func (c *cubeSandboxTemplateBuilder) Start(ctx context.Context, input templateBuildInput) (buildJobRef, error) {
	payload := struct {
		Image               string   `json:"image"`
		RegistryUsername    string   `json:"registryUsername,omitempty"`
		RegistryPassword    string   `json:"registryPassword,omitempty"`
		WritableLayerSize   string   `json:"writableLayerSize"`
		CPU                 uint32   `json:"cpu,omitempty"`
		Memory              uint32   `json:"memory,omitempty"`
		DNS                 []string `json:"dns,omitempty"`
		AllowOut            []string `json:"allowOut,omitempty"`
		DenyOut             []string `json:"denyOut,omitempty"`
		AllowInternetAccess bool     `json:"allowInternetAccess"`
		WithCubeCA          bool     `json:"with_cube_ca"`
		ExposedPorts        []int    `json:"exposedPorts"`
		ProbePort           int      `json:"probePort"`
		ProbePath           string   `json:"probePath"`
	}{
		Image: input.ImageRef, RegistryUsername: c.cfg.RegistryAuth.Username, RegistryPassword: c.cfg.RegistryAuth.Password,
		WritableLayerSize: input.DiskSize, CPU: input.CPU, Memory: input.Memory,
		DNS: c.cfg.Network.DNSServers, AllowOut: c.cfg.Network.AllowOutboundCIDRs, DenyOut: c.cfg.Network.DenyOutboundCIDRs,
		AllowInternetAccess: c.cfg.Network.AllowInternet, WithCubeCA: c.cfg.Network.InjectEgressCA,
		ExposedPorts: c.cfg.ExposedPorts, ProbePort: c.cfg.ProbePort, ProbePath: "/health",
	}
	var result struct {
		JobID      string `json:"jobID"`
		TemplateID string `json:"templateID"`
	}
	if err := c.http.call(ctx, http.MethodPost, c.apiURL+"/templates", payload, &result); err != nil {
		return "", err
	}
	if result.JobID == "" || result.TemplateID == "" {
		return "", fmt.Errorf("CubeSandbox returned an empty build or template ID")
	}
	return encodeJobRef(cubeSandboxBuildRef{result.TemplateID, result.JobID}), nil
}

func (*cubeSandboxTemplateBuilder) TemplateID(ref buildJobRef) (string, string) {
	if ref == "" {
		return "", ""
	}
	var job cubeSandboxBuildRef
	if err := json.Unmarshal([]byte(ref), &job); err != nil {
		return "", ""
	}
	return job.TemplateID, job.JobID
}

func (c *cubeSandboxTemplateBuilder) GetStatus(ctx context.Context, ref buildJobRef) (templateBuildStatus, error) {
	var job cubeSandboxBuildRef
	if err := json.Unmarshal([]byte(ref), &job); err != nil {
		return templateBuildStatus{}, err
	}
	endpoint := c.apiURL + "/templates/" + url.PathEscape(job.TemplateID) + "/builds/" + url.PathEscape(job.JobID) + "/status"
	var result struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := c.http.call(ctx, http.MethodGet, endpoint, nil, &result); err != nil {
		return templateBuildStatus{}, err
	}
	status := templateBuildStatus{buildJobStatus: buildJobStatus{State: "running", Message: result.Message}}
	switch result.Status {
	case "ready":
		status.State = "succeeded"
		status.TemplateID = job.TemplateID
	case "error":
		status.State = "failed"
	}
	return status, nil
}

func (*cubeSandboxTemplateBuilder) ReadLogs(context.Context, buildJobRef, string) (buildLogChunk, error) {
	return buildLogChunk{}, errPrebuildUnsupported
}
func (*cubeSandboxTemplateBuilder) Cancel(context.Context, buildJobRef) error {
	return errPrebuildUnsupported
}

func (*cubeSandboxTemplateBuilder) Capabilities() buildCapabilities { return buildCapabilities{} }

const templateDeleteHTTPTimeout = 90 * time.Second

type cubeSandboxTemplateDeleter struct {
	client *http.Client
	apiURL string
	apiKey string
}

func newCubeSandboxTemplateDeleter(apiURL, apiKey string, client *http.Client) *cubeSandboxTemplateDeleter {
	if client == nil {
		client = &http.Client{Timeout: templateDeleteHTTPTimeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &cubeSandboxTemplateDeleter{client: client, apiURL: apiURL, apiKey: apiKey}
}

func (d *cubeSandboxTemplateDeleter) Delete(ctx context.Context, templateID string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, d.apiURL+"/templates/"+url.PathEscape(templateID)+"?sync=true", nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+d.apiKey)
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}
