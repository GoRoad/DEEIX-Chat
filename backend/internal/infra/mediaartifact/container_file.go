package mediaartifact

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// LiteLLM 会将路由信息编码到 cntr_ 标识符中。拒绝路径分隔符和转义序列。
var containerIDPattern = regexp.MustCompile("^cntr_[A-Za-z0-9_+-]{1,1000}={0,2}$")
var containerFileIDPattern = regexp.MustCompile("^cfile_[A-Za-z0-9_-]{1,256}$")
var anthropicFileIDPattern = regexp.MustCompile("^file_[A-Za-z0-9_-]{1,256}$")

// DownloadContainerFile 仅对原服务发起受限的 GET，不跟随重定向，不接受模型提供的 URL。
func (c *Client) DownloadContainerFile(ctx context.Context, endpoint, key, containerID, fileID string, limit int64) ([]byte, error) {
	prefix, err := fileEndpoint(endpoint, key)
	if err != nil || !containerIDPattern.MatchString(containerID) || !containerFileIDPattern.MatchString(fileID) {
		return nil, errors.New("invalid container file reference")
	}
	result, err := c.download(ctx, downloadRequest{
		variant:         "container-file",
		url:             prefix + "/containers/" + url.PathEscape(containerID) + "/files/" + url.PathEscape(fileID) + "/content",
		trustedEndpoint: endpoint, providerBearerToken: key,
		timeout: 30 * time.Second, maxBytes: limit, failureLabel: "download container file",
	})
	return result.Data, err
}

func fileEndpoint(endpoint, key string) (string, error) {
	base, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") ||
		base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.ForceQuery ||
		strings.TrimSpace(key) == "" {
		return "", errors.New("invalid file endpoint")
	}
	prefix := strings.TrimRight(base.String(), "/")
	if !strings.HasSuffix(prefix, "/v1") {
		prefix += "/v1"
	}
	return prefix, nil
}

// DownloadAnthropicFile only accepts the Files API's generated, downloadable objects.
func (c *Client) DownloadAnthropicFile(ctx context.Context, endpoint, key, id string, limit int64) (string, []byte, error) {
	prefix, err := fileEndpoint(endpoint, key)
	if err != nil || !anthropicFileIDPattern.MatchString(id) || limit <= 0 {
		return "", nil, errors.New("invalid Anthropic file reference")
	}
	req := downloadRequest{variant: "container-file", url: prefix + "/files/" + id, trustedEndpoint: endpoint,
		headers: map[string]string{"x-api-key": strings.TrimSpace(key), "anthropic-version": "2023-06-01"},
		timeout: 15 * time.Second, maxBytes: 64 << 10, failureLabel: "read generated file metadata"}
	meta, err := c.download(ctx, req)
	if err != nil {
		return "", nil, err
	}
	var info struct {
		ID, Filename string
		Downloadable bool
		Size         int64 `json:"size_bytes"`
	}
	if json.Unmarshal(meta.Data, &info) != nil || info.ID != id || !info.Downloadable || info.Filename == "" || info.Size <= 0 || info.Size > limit {
		return "", nil, errors.New("invalid generated file metadata")
	}
	req.url += "/content"
	req.maxBytes = info.Size
	req.timeout = 30 * time.Second
	req.failureLabel = "download generated file"
	result, err := c.download(ctx, req)
	if err != nil {
		return "", nil, err
	}
	if int64(len(result.Data)) != info.Size {
		return "", nil, errors.New("incomplete generated file")
	}
	return info.Filename, result.Data, nil
}
