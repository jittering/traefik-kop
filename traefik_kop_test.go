package traefikkop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/go-connections/nat"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	"github.com/traefik/traefik/v3/pkg/config/dynamic"
	"github.com/traefik/traefik/v3/pkg/provider/docker"
	"github.com/traefik/traefik/v3/pkg/safe"
)

func init() {
	logrus.SetLevel(logrus.DebugLevel)
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
}

type fakeDockerClient struct {
	client.APIClient
	containers []container.Summary
	container  container.InspectResponse
	err        error
}

func (c *fakeDockerClient) ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error) {
	return c.containers, nil
}

func (c *fakeDockerClient) ContainerInspect(ctx context.Context, container string) (container.InspectResponse, error) {
	return c.container, c.err
}

func Test_replaceIPs(t *testing.T) {
	cfg := &dynamic.Configuration{}
	err := json.Unmarshal([]byte(NGINX_CONF_JSON), cfg)
	require.NoError(t, err)
	require.Contains(t, cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "172.20.0.2")

	fc := &dockerCache{client: &fakeDockerClient{}, list: nil, details: make(map[string]container.InspectResponse)}

	// replace and test check again
	replaceIPs(fc, cfg, "7.7.7.7")
	require.NotContains(t, cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "172.20.0.2")

	// full url
	require.Equal(t, "http://7.7.7.7:80", cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL)

	// test again with larger fixture, tcp service
	cfg = &dynamic.Configuration{}
	_, err = toml.DecodeFile("./fixtures/sample.toml", &cfg)
	require.NoError(t, err)
	require.Equal(t, "foobar", cfg.TCP.Services["TCPService0"].LoadBalancer.Servers[0].Address)
	replaceIPs(fc, cfg, "7.7.7.7")
	require.Equal(t, "7.7.7.7", cfg.TCP.Services["TCPService0"].LoadBalancer.Servers[0].Address)
}

func createTestClient(labels map[string]string) *fakeDockerClient {
	return &fakeDockerClient{
		containers: []container.Summary{
			container.Summary{
				ID: "foobar_id",
			},
		},
		container: container.InspectResponse{
			ContainerJSONBase: &types.ContainerJSONBase{
				ID:         "foobar_id",
				HostConfig: &container.HostConfig{},
			},
			Config: &container.Config{
				Labels: labels,
			},
		},
	}

}

func Test_replacePorts(t *testing.T) {
	log.Debug().Msg("Testing replacePorts")

	portLabel := "traefik.http.services.nginx.loadbalancer.server.port"
	dc := createTestClient(map[string]string{
		"traefik.http.services.nginx.loadbalancer.server.scheme": "http",
		portLabel: "8888",
	})

	fc := &dockerCache{client: dc, list: nil, details: make(map[string]container.InspectResponse)}

	cfg := &dynamic.Configuration{}
	err := json.Unmarshal([]byte(NGINX_CONF_JSON), cfg)
	require.NoError(t, err)

	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "172.20.0.2:80"))

	// explicit label present
	log.Debug().Msg("explicit label present")
	replaceIPs(fc, cfg, "4.4.4.4")
	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:8888"), "URL '%s' should end with '%s'", cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:8888")

	// without label but no port binding
	log.Debug().Msg("without label but no port binding")
	delete(dc.container.Config.Labels, portLabel)
	json.Unmarshal([]byte(NGINX_CONF_JSON), cfg)
	replaceIPs(fc, cfg, "4.4.4.4")
	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:80"))

	// with port binding
	log.Debug().Msg("with port binding")
	portMap := nat.PortMap{
		"80": []nat.PortBinding{
			{HostIP: "172.20.0.2", HostPort: "8888"},
		},
	}

	dc.container.HostConfig.PortBindings = portMap
	logJSON("container", dc.container)
	json.Unmarshal([]byte(NGINX_CONF_JSON), cfg)
	replaceIPs(fc, cfg, "4.4.4.4")
	require.False(t, strings.HasSuffix(cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:80"))
	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:8888"))
}

func Test_replacePortsNoService(t *testing.T) {

	portMap := nat.PortMap{
		"80": []nat.PortBinding{
			{HostIP: "172.20.0.2", HostPort: "8888"},
		},
	}

	dc := createTestClient(map[string]string{
		"traefik.http.routers.nginx.entrypoints": "web-secure",
	})
	fc := &dockerCache{client: dc, list: nil, details: make(map[string]container.InspectResponse)}

	cfg := &dynamic.Configuration{}
	err := json.Unmarshal([]byte(NGINX_CONF_JSON_DIFFRENT_SERVICE_NAME), cfg)
	require.NoError(t, err)

	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx-nginx@docker"].LoadBalancer.Servers[0].URL, "172.20.0.2:80"))

	// explicit label present
	replaceIPs(fc, cfg, "4.4.4.4")
	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx-nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:80"))

	// without label but no port binding
	json.Unmarshal([]byte(NGINX_CONF_JSON_DIFFRENT_SERVICE_NAME), cfg)
	replaceIPs(fc, cfg, "4.4.4.4")
	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx-nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:80"))

	// with port binding
	dc.container.HostConfig.PortBindings = portMap
	json.Unmarshal([]byte(NGINX_CONF_JSON_DIFFRENT_SERVICE_NAME), cfg)
	replaceIPs(fc, cfg, "4.4.4.4")
	require.False(t, strings.HasSuffix(cfg.HTTP.Services["nginx-nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:80"))
	require.True(t, strings.HasSuffix(cfg.HTTP.Services["nginx-nginx@docker"].LoadBalancer.Servers[0].URL, "4.4.4.4:8888"))
}

type failingStore struct {
	TraefikStore
	errs  []error
	calls int
}

func (s *failingStore) Store(conf dynamic.Configuration) error {
	idx := s.calls
	s.calls++
	if idx < len(s.errs) {
		return s.errs[idx]
	}
	return nil
}

func Test_createConfigHandler_StoreErrorDoesNotPanic(t *testing.T) {
	store := &failingStore{
		errs: []error{errors.New("redis connection refused"), nil},
	}
	dp := &docker.Provider{}
	dc := &fakeDockerClient{}
	handler := createConfigHandler(Config{SkipReplace: true}, store, dp, dc)

	conf := dynamic.Configuration{
		HTTP: &dynamic.HTTPConfiguration{},
		TCP:  &dynamic.TCPConfiguration{},
		UDP:  &dynamic.UDPConfiguration{},
	}

	require.NotPanics(t, func() {
		handler(conf)
	})
	require.Equal(t, 1, store.calls)

	require.NotPanics(t, func() {
		handler(conf)
	})
	require.Equal(t, 2, store.calls)
}

func TestPublishLatestConfigAfterRedisRecovery(t *testing.T) {
	server, store, conf := newTTLTestStore(t, 0)
	pool := safe.NewPool(context.Background())
	defer pool.Stop()
	handle := createConfigHandler(Config{SkipReplace: true}, store, &docker.Provider{}, createTestClient(nil))
	listener := refreshConfig(handle, nil, pool, 20*time.Millisecond)

	const key = "traefik/http/routers/nginx/rule"
	router := conf.HTTP.Routers["nginx@docker"]
	initial := router.Rule
	listener(conf)
	got, err := server.Get(key)
	require.NoError(t, err)
	require.Equal(t, initial, got)

	server.SetError("ERR unavailable")
	router.Rule = "Host(`intermediate.local`)"
	listener(conf)
	const latest = "Host(`latest.local`)"
	router.Rule = latest
	listener(conf)
	got, err = server.Get(key)
	require.NoError(t, err)
	require.Equal(t, initial, got)

	// No watcher update, container start, poll, or TTL renewal after recovery.
	server.SetError("")
	require.Eventually(t, func() bool {
		got, err := server.Get(key)
		return err == nil && got == latest
	}, 3*time.Second, 10*time.Millisecond)
}
