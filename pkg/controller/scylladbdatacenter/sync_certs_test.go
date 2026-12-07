package scylladbdatacenter

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	scyllav1alpha1 "github.com/scylladb/scylla-operator/pkg/api/scylla/v1alpha1"
	ocrypto "github.com/scylladb/scylla-operator/pkg/crypto"
	"github.com/scylladb/scylla-operator/pkg/ctrlclient"
	"github.com/scylladb/scylla-operator/pkg/kubecrypto"
	"github.com/scylladb/scylla-operator/pkg/naming"
	"github.com/scylladb/scylla-operator/pkg/pointer"
	"github.com/scylladb/scylla-operator/pkg/scheme"
	testcrypto "github.com/scylladb/scylla-operator/pkg/test/crypto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_makeScyllaConnectionConfig(t *testing.T) {
	tt := []struct {
		name            string
		sdc             *scyllav1alpha1.ScyllaDBDatacenter
		secrets         map[string]*corev1.Secret
		configMaps      map[string]*corev1.ConfigMap
		cqlsIngressPort int
		expected        *corev1.Secret
		expectedError   error
	}{
		{
			name: "single domain with port will generate bundle using explicit port",
			sdc: &scyllav1alpha1.ScyllaDBDatacenter{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo-ns",
					Name:      "bar",
				},
				Spec: scyllav1alpha1.ScyllaDBDatacenterSpec{
					ClusterName: "bar",
					DNSDomains: []string{
						"my-domain",
					},
					DatacenterName: pointer.Ptr("us-east-1"),
				},
			},
			secrets: map[string]*corev1.Secret{
				"bar-local-user-admin": {
					Data: map[string][]byte{
						"tls.crt": []byte("admin-certificate-data"),
						"tls.key": []byte("admin-certificate-key"),
					},
				},
			},
			configMaps: map[string]*corev1.ConfigMap{
				"bar-local-serving-ca": {
					Data: map[string]string{
						"ca-bundle.crt": "serving-certificate-data",
					},
				},
			},
			cqlsIngressPort: 9142,
			expected: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo-ns",
					Name:      "bar-local-cql-connection-configs-admin",
					Labels: map[string]string{
						"app":                          "scylla",
						"app.kubernetes.io/managed-by": "scylla-operator",
						"app.kubernetes.io/name":       "scylla",
						"scylla/cluster":               "bar",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "scylla.scylladb.com/v1alpha1",
							Kind:               "ScyllaDBDatacenter",
							Name:               "bar",
							Controller:         pointer.Ptr(true),
							BlockOwnerDeletion: pointer.Ptr(true),
						},
					},
				},
				Type: "Opaque",
				Data: map[string][]byte{
					"my-domain": []byte(strings.TrimPrefix(`
apiVersion: cqlclient.scylla.scylladb.com/v1alpha1
authInfos:
  admin:
    clientCertificateData: YWRtaW4tY2VydGlmaWNhdGUtZGF0YQ==
    clientKeyData: YWRtaW4tY2VydGlmaWNhdGUta2V5
    password: cassandra
    username: cassandra
contexts:
  default:
    authInfoName: admin
    datacenterName: us-east-1
currentContext: default
datacenters:
  us-east-1:
    certificateAuthorityData: c2VydmluZy1jZXJ0aWZpY2F0ZS1kYXRh
    nodeDomain: cql.my-domain
    server: cql.my-domain:9142
kind: CQLConnectionConfig
parameters:
  defaultConsistency: QUORUM
  defaultSerialConsistency: SERIAL
`, "\n")),
				},
			},
			expectedError: nil,
		},
		{
			name: "multi domain will generate multiple bundles",
			sdc: &scyllav1alpha1.ScyllaDBDatacenter{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo-ns",
					Name:      "bar",
				},
				Spec: scyllav1alpha1.ScyllaDBDatacenterSpec{
					ClusterName: "bar",
					DNSDomains: []string{
						"my-domain",
						"my-private-domain",
					},
					DatacenterName: pointer.Ptr("us-east-1"),
				},
			},
			secrets: map[string]*corev1.Secret{
				"bar-local-user-admin": {
					Data: map[string][]byte{
						"tls.crt": []byte("admin-certificate-data"),
						"tls.key": []byte("admin-certificate-key"),
					},
				},
			},
			configMaps: map[string]*corev1.ConfigMap{
				"bar-local-serving-ca": {
					Data: map[string]string{
						"ca-bundle.crt": "serving-certificate-data",
					},
				},
			},
			cqlsIngressPort: 0,
			expected: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo-ns",
					Name:      "bar-local-cql-connection-configs-admin",
					Labels: map[string]string{
						"app":                          "scylla",
						"app.kubernetes.io/managed-by": "scylla-operator",
						"app.kubernetes.io/name":       "scylla",
						"scylla/cluster":               "bar",
					},
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion:         "scylla.scylladb.com/v1alpha1",
							Kind:               "ScyllaDBDatacenter",
							Name:               "bar",
							Controller:         pointer.Ptr(true),
							BlockOwnerDeletion: pointer.Ptr(true),
						},
					},
				},
				Type: "Opaque",
				Data: map[string][]byte{
					"my-domain": []byte(strings.TrimPrefix(`
apiVersion: cqlclient.scylla.scylladb.com/v1alpha1
authInfos:
  admin:
    clientCertificateData: YWRtaW4tY2VydGlmaWNhdGUtZGF0YQ==
    clientKeyData: YWRtaW4tY2VydGlmaWNhdGUta2V5
    password: cassandra
    username: cassandra
contexts:
  default:
    authInfoName: admin
    datacenterName: us-east-1
currentContext: default
datacenters:
  us-east-1:
    certificateAuthorityData: c2VydmluZy1jZXJ0aWZpY2F0ZS1kYXRh
    nodeDomain: cql.my-domain
    server: cql.my-domain
kind: CQLConnectionConfig
parameters:
  defaultConsistency: QUORUM
  defaultSerialConsistency: SERIAL
`, "\n")),
					"my-private-domain": []byte(strings.TrimPrefix(`
apiVersion: cqlclient.scylla.scylladb.com/v1alpha1
authInfos:
  admin:
    clientCertificateData: YWRtaW4tY2VydGlmaWNhdGUtZGF0YQ==
    clientKeyData: YWRtaW4tY2VydGlmaWNhdGUta2V5
    password: cassandra
    username: cassandra
contexts:
  default:
    authInfoName: admin
    datacenterName: us-east-1
currentContext: default
datacenters:
  us-east-1:
    certificateAuthorityData: c2VydmluZy1jZXJ0aWZpY2F0ZS1kYXRh
    nodeDomain: cql.my-private-domain
    server: cql.my-private-domain
kind: CQLConnectionConfig
parameters:
  defaultConsistency: QUORUM
  defaultSerialConsistency: SERIAL
`, "\n")),
				},
			},
			expectedError: nil,
		},
	}
	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			got, err := makeScyllaConnectionConfig(tc.sdc, tc.secrets, tc.configMaps, tc.cqlsIngressPort)
			if !reflect.DeepEqual(err, tc.expectedError) {
				t.Errorf("expected error %#v, got %#v", tc.expectedError, err)
			}

			if !reflect.DeepEqual(got, tc.expected) {
				t.Errorf("expected and actual connection configs differ: %s", cmp.Diff(tc.expected, got))
			}
		})
	}
}

func Test_getMemberServiceHostIDs(t *testing.T) {
	t.Parallel()

	newService := func(name, serviceType string, annotations map[string]string) *corev1.Service {
		return &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "foo-ns",
				Name:      name,
				Labels: map[string]string{
					naming.ScyllaServiceTypeLabel: serviceType,
				},
				Annotations: annotations,
			},
		}
	}

	tt := []struct {
		name                        string
		serviceMap                  map[string]*corev1.Service
		expectedHostIDs             []string
		expectedProgressingMessages []string
	}{
		{
			name:                        "no services",
			serviceMap:                  map[string]*corev1.Service{},
			expectedHostIDs:             nil,
			expectedProgressingMessages: nil,
		},
		{
			name: "non-member services are ignored",
			serviceMap: map[string]*corev1.Service{
				"identity": newService("identity", string(naming.ScyllaServiceTypeIdentity), nil),
			},
			expectedHostIDs:             nil,
			expectedProgressingMessages: nil,
		},
		{
			name: "hostIDs and messages are sorted regardless of the map order",
			serviceMap: map[string]*corev1.Service{
				"member-2": newService("member-2", string(naming.ScyllaServiceTypeMember), map[string]string{
					naming.HostIDAnnotation: "b-host-id",
				}),
				"member-0": newService("member-0", string(naming.ScyllaServiceTypeMember), map[string]string{
					naming.HostIDAnnotation: "a-host-id",
				}),
				"member-3": newService("member-3", string(naming.ScyllaServiceTypeMember), nil),
				"member-1": newService("member-1", string(naming.ScyllaServiceTypeMember), map[string]string{
					naming.HostIDAnnotation: "",
				}),
			},
			expectedHostIDs: []string{"a-host-id", "b-host-id"},
			expectedProgressingMessages: []string{
				`waiting for service "foo-ns/member-1" to have a hostID set`,
				`waiting for service "foo-ns/member-3" to have a hostID set`,
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Run it multiple times so that the map iteration order gets a chance to differ.
			for range 10 {
				hostIDs, progressingMessages := getMemberServiceHostIDs(tc.serviceMap)
				if !reflect.DeepEqual(hostIDs, tc.expectedHostIDs) {
					t.Errorf("expected hostIDs %v, got %v", tc.expectedHostIDs, hostIDs)
				}
				if !reflect.DeepEqual(progressingMessages, tc.expectedProgressingMessages) {
					t.Errorf("expected progressing messages %v, got %v", tc.expectedProgressingMessages, progressingMessages)
				}
			}
		})
	}
}

func TestScyllaServingDNSNamesIncludeStableSharedClientService(t *testing.T) {
	t.Parallel()

	if got := naming.GetScyllaClusterLocalServingCAName("scylladb"); got != "scylladb-local-serving-ca" {
		t.Fatalf("unexpected shared serving CA ConfigMap name: %q", got)
	}
	if got := naming.GetScyllaClusterLocalServingCertName("scylladb"); got != "scylladb-local-serving-certs" {
		t.Fatalf("unexpected shared serving certificate Secret name: %q", got)
	}
	if kubecrypto.CABundleKey != "ca-bundle.crt" {
		t.Fatalf("unexpected shared serving CA ConfigMap key: %q", kubecrypto.CABundleKey)
	}

	serviceMap := map[string]*corev1.Service{
		"scylladb-client": {
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scylladb-client",
				Namespace: "sophena",
				Labels: map[string]string{
					naming.ScyllaServiceTypeLabel: string(naming.ScyllaServiceTypeIdentity),
				},
			},
			Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"},
		},
		"scylladb-dc-ad-1-0": {
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scylladb-dc-ad-1-0",
				Namespace: "sophena",
				Labels: map[string]string{
					naming.ScyllaServiceTypeLabel: string(naming.ScyllaServiceTypeMember),
				},
			},
			Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.11"},
		},
		"scylladb-dc-ad-2-0": {
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scylladb-dc-ad-2-0",
				Namespace: "sophena",
				Labels: map[string]string{
					naming.ScyllaServiceTypeLabel: string(naming.ScyllaServiceTypeMember),
				},
			},
			Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.12"},
		},
		"scylladb-dc-ad-3-0": {
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scylladb-dc-ad-3-0",
				Namespace: "sophena",
				Labels: map[string]string{
					naming.ScyllaServiceTypeLabel: string(naming.ScyllaServiceTypeMember),
				},
			},
			Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.13"},
		},
	}

	dnsNames, err := scyllaServingDNSNamesForServices(serviceMap, "cluster.local")
	if err != nil {
		t.Fatalf("can't collect serving DNS names: %v", err)
	}
	expected := []string{
		"scylladb-client.sophena.svc",
		"scylladb-client.sophena.svc.cluster.local",
		"scylladb-dc-ad-1-0.sophena.svc",
		"scylladb-dc-ad-1-0.sophena.svc.cluster.local",
		"scylladb-dc-ad-2-0.sophena.svc",
		"scylladb-dc-ad-2-0.sophena.svc.cluster.local",
		"scylladb-dc-ad-3-0.sophena.svc",
		"scylladb-dc-ad-3-0.sophena.svc.cluster.local",
	}
	if !reflect.DeepEqual(dnsNames, expected) {
		t.Fatalf("expected serving SANs %v, got %v", expected, dnsNames)
	}

	ipAddresses, err := scyllaServingServiceIPAddresses(serviceMap)
	if err != nil {
		t.Fatalf("can't collect serving Service IP addresses: %v", err)
	}
	gotIPs := make([]string, 0, len(ipAddresses))
	for _, ipAddress := range ipAddresses {
		gotIPs = append(gotIPs, ipAddress.String())
	}
	expectedIPs := []string{"10.96.0.10", "10.96.0.11", "10.96.0.12", "10.96.0.13"}
	if !reflect.DeepEqual(gotIPs, expectedIPs) {
		t.Fatalf("expected identity and every member Service IP SAN %v, got %v", expectedIPs, gotIPs)
	}
}

func TestScyllaServingCertificateNeedsPodIPs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		exposeOptions *scyllav1alpha1.ExposeOptions
		expected      bool
	}{
		{
			name:     "default stable service broadcast",
			expected: false,
		},
		{
			name: "explicit stable service broadcast",
			exposeOptions: &scyllav1alpha1.ExposeOptions{
				BroadcastOptions: &scyllav1alpha1.NodeBroadcastOptions{
					Clients: scyllav1alpha1.BroadcastOptions{Type: scyllav1alpha1.BroadcastAddressTypeServiceClusterIP},
				},
			},
			expected: false,
		},
		{
			name: "load balancer broadcast",
			exposeOptions: &scyllav1alpha1.ExposeOptions{
				BroadcastOptions: &scyllav1alpha1.NodeBroadcastOptions{
					Clients: scyllav1alpha1.BroadcastOptions{Type: scyllav1alpha1.BroadcastAddressTypeServiceLoadBalancerIngress},
				},
			},
			expected: false,
		},
		{
			name: "pod IP broadcast",
			exposeOptions: &scyllav1alpha1.ExposeOptions{
				BroadcastOptions: &scyllav1alpha1.NodeBroadcastOptions{
					Clients: scyllav1alpha1.BroadcastOptions{Type: scyllav1alpha1.BroadcastAddressTypePodIP},
				},
			},
			expected: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			sdc := &scyllav1alpha1.ScyllaDBDatacenter{
				Spec: scyllav1alpha1.ScyllaDBDatacenterSpec{ExposeOptions: test.exposeOptions},
			}
			if got := scyllaServingCertificateNeedsPodIPs(sdc); got != test.expected {
				t.Fatalf("scyllaServingCertificateNeedsPodIPs() = %t, want %t", got, test.expected)
			}
		})
	}
}

func TestScyllaServingCertificateKeepsStableSANsAcrossPodIPChanges(t *testing.T) {
	t.Parallel()

	const (
		namespace  = "scylla"
		sdcName    = "basic"
		memberName = "basic-dc-rack-0"
		oldPodIP   = "10.1.0.10"
		newPodIP   = "10.1.0.11"
	)

	keyGeneratorConfigs := []ocrypto.KeyGeneratorConfig{
		{Type: ocrypto.RSAKeyType, KeySize: 2048, BufferSizeMin: 1, BufferSizeMax: 4, BufferDelay: time.Hour},
		{Type: ocrypto.ECDSAKeyType, KeySize: 256, BufferSizeMin: 1, BufferSizeMax: 4, BufferDelay: time.Hour},
	}

	tests := []struct {
		name                 string
		broadcastAddressType scyllav1alpha1.BroadcastAddressType
		expectReissue        bool
	}{
		{
			name:                 "ServiceClusterIP broadcast keeps the certificate",
			broadcastAddressType: scyllav1alpha1.BroadcastAddressTypeServiceClusterIP,
			expectReissue:        false,
		},
		{
			name:                 "PodIP broadcast reissues the certificate for the new Pod IP",
			broadcastAddressType: scyllav1alpha1.BroadcastAddressTypePodIP,
			expectReissue:        true,
		},
	}

	for _, keyGeneratorConfig := range keyGeneratorConfigs {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/%s", keyGeneratorConfig.Type, test.name), func(t *testing.T) {
				t.Parallel()

				keyGenerator, err := ocrypto.NewKeyGenerator(keyGeneratorConfig)
				if err != nil {
					t.Fatalf("can't create key generator: %v", err)
				}
				testcrypto.StartKeyGenerator(t, keyGenerator)

				sdc := &scyllav1alpha1.ScyllaDBDatacenter{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sdcName,
						Namespace: namespace,
						UID:       "sdc-uid",
					},
					Spec: scyllav1alpha1.ScyllaDBDatacenterSpec{
						ClusterName:          "basic",
						ScyllaDBManagerAgent: &scyllav1alpha1.ScyllaDBManagerAgent{},
						ExposeOptions: &scyllav1alpha1.ExposeOptions{
							BroadcastOptions: &scyllav1alpha1.NodeBroadcastOptions{
								Clients: scyllav1alpha1.BroadcastOptions{Type: test.broadcastAddressType},
								Nodes:   scyllav1alpha1.BroadcastOptions{Type: scyllav1alpha1.BroadcastAddressTypeServiceClusterIP},
							},
						},
					},
				}
				serviceMap := map[string]*corev1.Service{
					"basic-client": {
						ObjectMeta: metav1.ObjectMeta{
							Name:      "basic-client",
							Namespace: namespace,
							Labels:    map[string]string{naming.ScyllaServiceTypeLabel: string(naming.ScyllaServiceTypeIdentity)},
						},
						Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10"},
					},
					memberName: {
						ObjectMeta: metav1.ObjectMeta{
							Name:      memberName,
							Namespace: namespace,
							Labels:    map[string]string{naming.ScyllaServiceTypeLabel: string(naming.ScyllaServiceTypeMember)},
						},
						Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.11"},
					},
				}
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: memberName, Namespace: namespace},
					Status:     corev1.PodStatus{PodIP: oldPodIP},
				}

				c := fake.NewClientBuilder().
					WithScheme(scheme.Scheme).
					WithObjects(
						&scyllav1alpha1.ScyllaOperatorConfig{
							ObjectMeta: metav1.ObjectMeta{Name: naming.SingletonName},
							Status: scyllav1alpha1.ScyllaOperatorConfigStatus{
								ClusterDomain: pointer.Ptr("cluster.local"),
							},
						},
						pod,
					).
					WithStatusSubresource(&corev1.Pod{}).
					Build()
				controller := &Controller{
					client:        ctrlclient.NewReadYourWritesClient(c),
					eventRecorder: record.NewFakeRecorder(100),
					keyGetter:     keyGenerator,
				}

				servingCertName := naming.GetScyllaClusterLocalServingCertName(sdcName)
				listSecretsAndConfigMaps := func() (map[string]*corev1.Secret, map[string]*corev1.ConfigMap) {
					t.Helper()

					secretList := &corev1.SecretList{}
					if err := c.List(t.Context(), secretList); err != nil {
						t.Fatalf("can't list Secrets: %v", err)
					}
					secrets := make(map[string]*corev1.Secret, len(secretList.Items))
					for i := range secretList.Items {
						secrets[secretList.Items[i].Name] = &secretList.Items[i]
					}
					configMapList := &corev1.ConfigMapList{}
					if err := c.List(t.Context(), configMapList); err != nil {
						t.Fatalf("can't list ConfigMaps: %v", err)
					}
					configMaps := make(map[string]*corev1.ConfigMap, len(configMapList.Items))
					for i := range configMapList.Items {
						configMaps[configMapList.Items[i].Name] = &configMapList.Items[i]
					}
					return secrets, configMaps
				}
				syncAndGetServingCert := func() *corev1.Secret {
					t.Helper()

					secrets, configMaps := listSecretsAndConfigMaps()
					// The first pass creates the signers and the admin client certificate that
					// the connection bundle is built from, so it converges on the next pass.
					var err error
					for range 3 {
						_, err = controller.syncCerts(t.Context(), sdc, secrets, configMaps, serviceMap)
						if err == nil {
							break
						}
						secrets, configMaps = listSecretsAndConfigMaps()
					}
					if err != nil {
						t.Fatalf("can't sync certificates: %v", err)
					}

					secret := &corev1.Secret{}
					if err := c.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: servingCertName}, secret); err != nil {
						t.Fatalf("can't get serving certificate Secret: %v", err)
					}
					return secret
				}
				certificateIPs := func(secret *corev1.Secret) []string {
					t.Helper()

					certs, err := ocrypto.DecodeCertificates(secret.Data[corev1.TLSCertKey])
					if err != nil || len(certs) == 0 {
						t.Fatalf("can't decode serving certificate: %v", err)
					}
					if got, want := certs[0].PublicKeyAlgorithm.String(), string(keyGeneratorConfig.Type); got != want {
						t.Fatalf("expected serving certificate key algorithm %q, got %q", want, got)
					}
					ips := make([]string, 0, len(certs[0].IPAddresses))
					for _, ip := range certs[0].IPAddresses {
						ips = append(ips, ip.String())
					}
					return ips
				}

				initial := syncAndGetServingCert()
				initialIPs := certificateIPs(initial)
				if slices.Contains(initialIPs, oldPodIP) != test.expectReissue {
					t.Fatalf("unexpected Pod IP presence in initial serving certificate IPs %v", initialIPs)
				}

				pod.Status.PodIP = newPodIP
				if err := c.Status().Update(t.Context(), pod); err != nil {
					t.Fatalf("can't update Pod IP: %v", err)
				}

				rotated := syncAndGetServingCert()
				rotatedIPs := certificateIPs(rotated)
				certChanged := !reflect.DeepEqual(initial.Data[corev1.TLSCertKey], rotated.Data[corev1.TLSCertKey])
				if certChanged != test.expectReissue {
					t.Fatalf("expected certificate reissue %t, got %t (IPs before %v, after %v)", test.expectReissue, certChanged, initialIPs, rotatedIPs)
				}
				if test.expectReissue && !slices.Contains(rotatedIPs, newPodIP) {
					t.Fatalf("expected reissued serving certificate to contain the new Pod IP, got %v", rotatedIPs)
				}
				if !test.expectReissue && initial.ResourceVersion != rotated.ResourceVersion {
					t.Fatalf("expected serving certificate Secret to stay unchanged, ResourceVersion changed from %q to %q", initial.ResourceVersion, rotated.ResourceVersion)
				}
			})
		}
	}
}

func TestAgentServingCertificateUsesConfiguredClusterDomain(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(&scyllav1alpha1.ScyllaOperatorConfig{
			ObjectMeta: metav1.ObjectMeta{Name: naming.SingletonName},
			Spec: scyllav1alpha1.ScyllaOperatorConfigSpec{
				ConfiguredClusterDomain: pointer.Ptr("custom.cluster.example."),
			},
			Status: scyllav1alpha1.ScyllaOperatorConfigStatus{
				ClusterDomain: pointer.Ptr("discovered.invalid"),
			},
		}).
		Build()
	controller := &Controller{
		client: ctrlclient.NewReadYourWritesClient(c),
	}
	domain, err := controller.clusterDomain(t.Context())
	if err != nil {
		t.Fatalf("can't resolve configured cluster domain: %v", err)
	}
	if domain != "custom.cluster.example" {
		t.Fatalf("expected configured cluster domain without trailing dot, got %q", domain)
	}
}
