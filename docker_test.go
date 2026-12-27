package traefikkop

import (
	"context"
	"log"
	"os"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/docker/docker/client"
	"github.com/gofiber/fiber/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/traefik/traefik/v3/pkg/config/label"
)

var app *fiber.App
var dockerEndpoint string
var dc client.APIClient
var dockerAPI = &DockerAPIStub{}

func setup() {
	os.Unsetenv("DOCKER_HOST") // make sure this doesn't interfere with our client setup
	app, dockerEndpoint = createHTTPServer()
	var err error
	dc, err = createDockerClient(dockerEndpoint)
	if err != nil {
		log.Fatal(err)
	}
}

func teardown() {
	err := app.Shutdown()
	if err != nil {
		log.Fatal(err)
	}
}

func TestMain(m *testing.M) {
	setup()

	code := m.Run()

	teardown()

	os.Exit(code)
}

func Test_httpServerVersion(t *testing.T) {
	v, err := dc.ServerVersion(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "29.0.0", v.Version)
	assert.Equal(t, "1.45", v.APIVersion)
}

func Test_helloWorld(t *testing.T) {
	store := processFile(t, "helloworld.yml")

	assert.NotNil(t, store)

	assert.Equal(t, "hello1", g(store, "traefik/http/routers/hello1/service"))
	assert.Equal(t, "hello2", g(store, "traefik/http/routers/hello2/service"))
	assert.NotEmpty(t, g(store, "traefik/http/routers/hello1/tls/certResolver"))
	assert.NotEmpty(t, g(store, "traefik/http/routers/hello2/tls/certResolver"))
	assert.Empty(t, g(store, "traefik/http/routers/hello1/entryPoints/0"))
	assert.Empty(t, g(store, "traefik/http/routers/hello2/entryPoints/0"))

	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://192.168.100.100:5555"},
		{"hello2", "http", "http://192.168.100.100:5566"},
	})

	// assertServiceIP(t, store, "hello1", "http://192.168.100.100:5555")
	// assert.Equal(t, "http://192.168.100.100:5555", g(store, "traefik/http/services/hello1/loadBalancer/servers/0/url"))
	// assert.Equal(t, "http://192.168.100.100:5566", g(store, "traefik/http/services/hello2/loadBalancer/servers/0/url"))
}

func Test_helloDetect(t *testing.T) {
	// both services get mapped to the same port (error case)
	store := processFile(t, "hellodetect.yml")
	assertServiceIPs(t, store, []svc{
		{"hello-detect", "http", "http://192.168.100.100:5577"},
		{"hello-detect2", "http", "http://192.168.100.100:5577"},
	})
}

func Test_helloIP(t *testing.T) {
	// override ip via labels
	store := processFile(t, "helloip.yml")
	assertServiceIPs(t, store, []svc{
		{"helloip", "http", "http://4.4.4.4:5599"},
		{"helloip2", "http", "http://3.3.3.3:5599"},
	})
}

func Test_helloNetwork(t *testing.T) {
	// use ip from specific docker network
	store := processFile(t, "network.yml")
	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://10.10.10.5:5555"},
	})
}

func Test_TCP(t *testing.T) {
	// tcp service
	store := processFile(t, "gitea.yml")
	assertServiceIPs(t, store, []svc{
		{"gitea-ssh", "tcp", "192.168.100.100:20022"},
	})
}

func Test_TCPMQTT(t *testing.T) {
	// from https://github.com/jittering/traefik-kop/issues/35
	store := processFile(t, "mqtt.yml")
	assertServiceIPs(t, store, []svc{
		{"mqtt", "http", "http://192.168.100.100:9001"},
		{"mqtt", "tcp", "192.168.100.100:1883"},
	})
}

func Test_helloWorldNoCert(t *testing.T) {
	store := processFile(t, "hello-no-cert.yml")

	assert.Equal(t, "hello1", g(store, "traefik/http/routers/hello1/service"))
	assert.Empty(t, g(store, "traefik/http/routers/hello1/tls/certResolver"))

	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://192.168.100.100:5555"},
	})
}

func Test_routerTLSWithoutCertResolver(t *testing.T) {
	store := processFile(t, "musicassistant-tls.yml")

	assert.Equal(t, "true", g(store, "traefik/http/routers/musicassistant/tls"))
}

func Test_retryMiddleware(t *testing.T) {
	store := processFile(t, "retry.yml")
	assert.Equal(t, "retry", g(store, "traefik/http/routers/router-0/service"))
	assert.Equal(t, "retry-mid-0", g(store, "traefik/http/routers/router-0/middlewares/0"))
	assert.Equal(t, "5", g(store, "traefik/http/middlewares/retry-mid-0/retry/attempts"))
	assert.Equal(t, "200ms", g(store, "traefik/http/middlewares/retry-mid-0/retry/initialInterval"))
	assertServiceIPs(t, store, []svc{{"retry", "http", "http://192.168.100.100:5555"}})
}

func Test_retryStatusMiddleware(t *testing.T) {
	redis := miniredis.RunT(t)
	store := NewRedisStore("retry-test", redis.Addr(), 0, "", "", 0, nil, "", nil)
	processFileWithConfig(t, store, nil, "retry-status.yml")
	assert.Equal(t, "retry", g(store, "traefik/http/routers/router-0/service"))
	assert.Equal(t, "retry-mid-0", g(store, "traefik/http/routers/router-0/middlewares/0"))
	assert.Equal(t, "5", g(store, "traefik/http/middlewares/retry-mid-0/retry/attempts"))
	assert.Equal(t, "200ms", g(store, "traefik/http/middlewares/retry-mid-0/retry/initialInterval"))
	assert.Equal(t, "400", g(store, "traefik/http/middlewares/retry-mid-0/retry/status/0"))
	assert.Equal(t, "500-599", g(store, "traefik/http/middlewares/retry-mid-0/retry/status/1"))
	assertServiceIPs(t, store, []svc{{"retry", "http", "http://192.168.100.100:5555"}})
	assert.Equal(t, "healthy", g(store, "traefik/http/routers/healthy/service"))
	assertServiceIPs(t, store, []svc{{"healthy", "http", "http://192.168.100.100:5566"}})
}

func Test_retryStatusAcceptedWhenUnused(t *testing.T) {
	// Issue #99 also occurred without a router referencing the middleware.
	labels := map[string]string{
		"traefik.http.routers.router-0.rule":                         "Host(`retry.local`)",
		"traefik.http.middlewares.retry-mid-0.retry.attempts":        "5",
		"traefik.http.middlewares.retry-mid-0.retry.initialInterval": "200ms",
		"traefik.http.middlewares.retry-mid-0.retry.status":          "400,500-599",
	}
	conf, err := label.DecodeConfiguration(labels)
	require.NoError(t, err)
	require.NotNil(t, conf.HTTP.Middlewares["retry-mid-0"])
	require.NotNil(t, conf.HTTP.Middlewares["retry-mid-0"].Retry)
	assert.Equal(t, []string{"400", "500-599"}, conf.HTTP.Middlewares["retry-mid-0"].Retry.Status)
}

func Test_mixedCaseNames(t *testing.T) {
	store := processFile(t, "mixed-case.yml")

	assertServiceIPs(t, store, []svc{
		{"helloworld", "http", "http://192.168.100.100:5555"},
		{"MyApi", "http", "http://192.168.100.200:5566"},
		{"OtherApp", "http", "http://192.168.100.100:9000"},
		{"MyDns", "udp", "192.168.100.100:5588"},
	})

	// no container is in the namespace
	store = processFileWithConfig(t, nil, &Config{Namespace: []string{"foobar"}}, "mixed-case.yml")
	assert.Empty(t, g(store, "traefik/http/routers/HelloWorld/service"))
	assert.Empty(t, g(store, "traefik/http/services/helloworld/loadBalancer/servers/0/url"))
}

func g(s TraefikStore, k string) string {
	v, err := s.Get(k)
	if err != nil {
		return ""
	}
	return v
}

func Test_helloWorldIgnore(t *testing.T) {
	store := processFile(t, "hello-ignore.yml")
	assert.Empty(t, g(store, "traefik/http/routers/hello1/service"))

	store = processFileWithConfig(t, nil, &Config{Namespace: []string{"foobar"}}, "hello-ignore.yml")
	assert.Equal(t, "hello1", g(store, "traefik/http/routers/hello1/service"))
	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://192.168.100.100:5555"},
	})
}

func Test_helloWorldMultiNS(t *testing.T) {
	store := processFile(t, "hello-multi-ns.yml")
	assert.Empty(t, g(store, "traefik/http/routers/hello1/service"))

	store = processFileWithConfig(t, nil, &Config{Namespace: []string{"foobar"}}, "hello-multi-ns.yml")
	assert.Equal(t, "hello1", g(store, "traefik/http/routers/hello1/service"))
	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://192.168.100.100:5555"},
	})

	store = processFileWithConfig(t, nil, &Config{Namespace: []string{"xyz"}}, "hello-multi-ns.yml")
	assert.Equal(t, "hello1", g(store, "traefik/http/routers/hello1/service"))
	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://192.168.100.100:5555"},
	})

	store = processFileWithConfig(t, nil, &Config{Namespace: []string{"foobar", "xyz"}}, "hello-multi-ns.yml")
	assert.Equal(t, "hello1", g(store, "traefik/http/routers/hello1/service"))
	assertServiceIPs(t, store, []svc{
		{"hello1", "http", "http://192.168.100.100:5555"},
	})

	store = processFileWithConfig(t, nil, &Config{Namespace: []string{"abc"}}, "hello-multi-ns.yml")
	assert.Empty(t, g(store, "traefik/http/routers/hello1/service"))
}

func Test_helloWorldAutoMapped(t *testing.T) {
	store := processFile(t, "hello-automapped.yml")
	assert.Equal(t, "hello", g(store, "traefik/http/routers/hello/service"))
	assertServiceIPs(t, store, []svc{
		{"hello", "http", "http://192.168.100.100:12345"},
	})
}

func Test_samePrefix(t *testing.T) {
	store := processFile(t, "prefix.yml")

	// Two services `hello` and `hello-test`.
	// The former's name is a prefix of the latter. Ensure the matching does not mix them up.
	assertServiceIPs(t, store, []svc{
		{"hello", "http", "http://192.168.100.100:5555"},
		{"hello-test", "http", "http://192.168.100.100:5566"},
	})
}

// Should be able to merge loadbalanced services
func Test_loadbalance(t *testing.T) {
	store := processFile(t, "loadbalance1.yml", "loadbalance2.yml")

	url1 := g(store, "traefik/http/services/lbtest/loadBalancer/servers/0/url")
	url2 := g(store, "traefik/http/services/lbtest/loadBalancer/servers/1/url")

	assert.NotEmpty(t, url1)
	assert.NotEmpty(t, url2)

	urls := []string{url1, url2}

	assert.Contains(t, urls, "http://192.168.100.100:5555")
	assert.Contains(t, urls, "http://192.168.100.100:5556")
}
