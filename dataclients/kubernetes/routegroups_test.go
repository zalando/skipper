package kubernetes_test

import (
	"bytes"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	"github.com/zalando/skipper/dataclients/kubernetes"
	"github.com/zalando/skipper/dataclients/kubernetes/kubernetestest"
	"github.com/zalando/skipper/eskip"
)

func TestRouteGroupExamples(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/examples")
}

func TestRouteGroupConvert(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/convert")
}

func TestRouteGroupClusterState(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/cluster-state")
}

func TestRouteGroupTraffic(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/traffic")
}

func TestRouteGroupTrafficSegment(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/traffic-segment")
}

func TestRouteGroupEastWest(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/east-west")
}

func TestRouteGroupEastWestRange(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/east-west-range")
}

func TestRouteGroupHTTPSRedirect(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/https-redirect")
}

func TestRouteGroupDefaultFilters(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/default-filters")
}

func TestRouteGroupWithIngress(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/with-ingress")
}

func TestRouteGroupTracingTag(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/tracing-tag")
}

func TestRouteGroupExternalName(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/external-name")
}

func TestRouteGroupDefaultLoadBalancerAlgorithm(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/loadbalancer-algorithm")
}

func TestRouteGroupTLS(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/tls")
}

func TestRouteGroupAnnotationConfig(t *testing.T) {
	kubernetestest.FixturesToTest(t,
		"testdata/routegroups/annotation-predicates",
		"testdata/routegroups/annotation-filters")
}

func TestRouteGroupBackends(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/backends")
}

func TestRouteGroupZoneAwareneTraffic(t *testing.T) {
	kubernetestest.FixturesToTest(t, "testdata/routegroups/zone-aware-traffic")
}

func TestRouteGroupNamedRoutes(t *testing.T) {
	const commonServices = `apiVersion: v1
kind: Service
metadata:
  name: svc-a
  namespace: prod
spec:
  ports:
  - port: 80
    protocol: TCP
    targetPort: 80
  type: ClusterIP
---
apiVersion: v1
kind: Endpoints
metadata:
  name: svc-a
  namespace: prod
subsets:
- addresses:
  - ip: 10.2.0.1
  ports:
  - port: 80
---
apiVersion: v1
kind: Service
metadata:
  name: svc-b
  namespace: prod
spec:
  ports:
  - port: 80
    protocol: TCP
    targetPort: 80
  type: ClusterIP
---
apiVersion: v1
kind: Endpoints
metadata:
  name: svc-b
  namespace: prod
subsets:
- addresses:
  - ip: 10.2.0.2
  ports:
  - port: 80
`

	type routeIdentity struct {
		path    string
		method  string
		backend string
	}

	extractIdentity := func(r *eskip.Route) routeIdentity {
		var id routeIdentity
		id.backend = r.Backend
		for _, p := range r.Predicates {
			if len(p.Args) == 0 {
				continue
			}
			arg, _ := p.Args[0].(string)
			switch p.Name {
			case "Path", "PathSubtree":
				id.path = arg
			case "Method":
				id.method = arg
			}
		}
		return id
	}

	tests := []struct {
		name           string
		routeGroupYAML string
		options        func(o *kubernetes.Options)
		expectedIDs    map[string]routeIdentity
		expectWarning  bool
	}{
		{
			name: "named route without methods",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: contacts
    pathSubtree: /contacts
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__contacts_0": {
					path:    "/contacts",
					backend: "http://10.2.0.1:80",
				},
			},
		},
		{
			name: "named route with single method omits method discriminator",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: get-contacts
    path: /contacts
    methods:
    - GET
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__get_contacts_0": {
					path:    "/contacts",
					method:  "GET",
					backend: "http://10.2.0.1:80",
				},
			},
		},
		{
			name: "reordered named routes retain original IDs - order A",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: contacts
    path: /contacts
  - name: orders
    path: /orders
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__contacts_0": {
					path:    "/contacts",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__orders_0": {
					path:    "/orders",
					backend: "http://10.2.0.1:80",
				},
			},
		},
		{
			name: "reordered named routes retain original IDs - order B",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: orders
    path: /orders
  - name: contacts
    path: /contacts
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__orders_0": {
					path:    "/orders",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__contacts_0": {
					path:    "/contacts",
					backend: "http://10.2.0.1:80",
				},
			},
		},
		{
			name: "mixed named, omitted, and explicitly empty names",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - path: /omitted
  - name: ""
    path: /empty
  - name: contacts
    path: /contacts
  - path: /omitted-get
    methods:
    - GET
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__all__0_0": {
					path:    "/omitted",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/empty",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__contacts_0": {
					path:    "/contacts",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__get__3_0": {
					path:    "/omitted-get",
					method:  "GET",
					backend: "http://10.2.0.1:80",
				},
			},
		},
		{
			name: "multiple backends and multiple HTTP methods retain route name",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  - name: svc-b
    type: service
    serviceName: svc-b
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: contacts
    path: /contacts
    methods:
    - GET
    - POST
    backends:
    - backendName: svc-a
      weight: 80
    - backendName: svc-b
      weight: 20
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__contacts__get_0": {
					path:    "/contacts",
					method:  "GET",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__contacts__get_1": {
					path:    "/contacts",
					method:  "GET",
					backend: "http://10.2.0.2:80",
				},
				"kube_rg__prod__my_routegroup__contacts__post_0": {
					path:    "/contacts",
					method:  "POST",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__contacts__post_1": {
					path:    "/contacts",
					method:  "POST",
					backend: "http://10.2.0.2:80",
				},
			},
		},
		{
			name: "duplicate names both fall back to positional IDs",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: contacts
    path: /contacts-v1
  - name: contacts
    path: /contacts-v2
  - name: orders
    path: /orders
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__all__0_0": {
					path:    "/contacts-v1",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/contacts-v2",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__orders_0": {
					path:    "/orders",
					backend: "http://10.2.0.1:80",
				},
			},
			expectWarning: true,
		},
		{
			name: "normalized name collision falls back for both routes",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: my-contacts
    path: /contacts-hyphen
  - name: my_contacts
    path: /contacts-underscore
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__all__0_0": {
					path:    "/contacts-hyphen",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/contacts-underscore",
					backend: "http://10.2.0.1:80",
				},
			},
			expectWarning: true,
		},
		{
			name: "named route colliding with unnamed positional ID falls back",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - path: /unnamed-first
  - name: all--0
    path: /colliding-named
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__all__0_0": {
					path:    "/unnamed-first",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/colliding-named",
					backend: "http://10.2.0.1:80",
				},
			},
			expectWarning: true,
		},
		{
			name: "named route before unnamed route colliding with positional ID falls back",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: all__1
    path: /colliding-named
  - path: /unnamed-second
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__all__0_0": {
					path:    "/colliding-named",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/unnamed-second",
					backend: "http://10.2.0.1:80",
				},
			},
			expectWarning: true,
		},
		{
			name: "cascading collision with fallback positional ID falls back cleanly",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: dup
    path: /dup-1
  - name: dup
    path: /dup-2
  - name: all__0
    path: /targets-fallback
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__all__0_0": {
					path:    "/dup-1",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/dup-2",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__2_0": {
					path:    "/targets-fallback",
					backend: "http://10.2.0.1:80",
				},
			},
			expectWarning: true,
		},
		{
			name: "multi-method named route colliding with another named route falls back",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: contacts
    path: /contacts
    methods:
    - GET
    - POST
  - name: contacts__get
    path: /contacts-get
`,
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__get__0_0": {
					path:    "/contacts",
					method:  "GET",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__post__0_0": {
					path:    "/contacts",
					method:  "POST",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__prod__my_routegroup__all__1_0": {
					path:    "/contacts-get",
					backend: "http://10.2.0.1:80",
				},
			},
			expectWarning: true,
		},
		{
			name: "internal east-west range host preserves internal prefix",
			routeGroupYAML: `apiVersion: zalando.org/v1
kind: RouteGroup
metadata:
  name: my-routegroup
  namespace: prod
spec:
  hosts:
  - api.example.org
  - api.internal.cluster.local
  backends:
  - name: svc-a
    type: service
    serviceName: svc-a
    servicePort: 80
  defaultBackends:
  - backendName: svc-a
  routes:
  - name: contacts
    path: /contacts
`,
			options: func(o *kubernetes.Options) {
				o.KubernetesEastWestRangeDomains = []string{"internal.cluster.local"}
			},
			expectedIDs: map[string]routeIdentity{
				"kube_rg__prod__my_routegroup__contacts_0": {
					path:    "/contacts",
					backend: "http://10.2.0.1:80",
				},
				"kube_rg__internal_prod__my_routegroup__contacts_0": {
					path:    "/contacts",
					backend: "http://10.2.0.1:80",
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			oldOut := log.StandardLogger().Out
			oldLevel := log.GetLevel()
			log.SetOutput(&logBuf)
			log.SetLevel(log.WarnLevel)
			t.Cleanup(func() {
				log.SetOutput(oldOut)
				log.SetLevel(oldLevel)
			})

			spec := commonServices + "---\n" + tc.routeGroupYAML
			api, err := kubernetestest.NewAPI(kubernetestest.TestAPIOptions{}, strings.NewReader(spec))
			if err != nil {
				t.Fatalf("failed to create test API: %v", err)
			}
			srv := httptest.NewServer(api)
			defer srv.Close()

			opts := kubernetes.Options{
				KubernetesURL:         srv.URL,
				DisableCatchAllRoutes: true,
			}
			if tc.options != nil {
				tc.options(&opts)
			}

			client, err := kubernetes.New(opts)
			if err != nil {
				t.Fatalf("failed to create kubernetes client: %v", err)
			}
			defer client.Close()

			routes, err := client.LoadAll()
			if err != nil {
				t.Fatalf("LoadAll failed: %v", err)
			}

			got := make(map[string]routeIdentity, len(routes))
			for _, r := range routes {
				if _, dup := got[r.Id]; dup {
					t.Fatalf("duplicate generated route ID %q", r.Id)
				}
				got[r.Id] = extractIdentity(r)
			}

			if !reflect.DeepEqual(got, tc.expectedIDs) {
				t.Fatalf("unexpected generated routes:\ngot:  %#v\nwant: %#v", got, tc.expectedIDs)
			}

			logs := logBuf.String()
			hasWarning := strings.Contains(logs, "level=warning")
			if tc.expectWarning && !hasWarning {
				t.Fatalf("expected warning log, got: %q", logs)
			}
			if !tc.expectWarning && hasWarning {
				t.Fatalf("unexpected warning log: %q", logs)
			}
		})
	}
}
