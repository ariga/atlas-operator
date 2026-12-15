// Copyright 2026 The Atlas Operator Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"ariga.io/atlas/atlasexec"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// A runner pod reports the result of its run to the operator over gRPC, with
// mutual TLS:
//
//   - The operator keeps a CA in a Secret of its namespace. It serves the results
//     endpoint with a certificate signed by that CA.
//   - Each run gets a client certificate signed by the CA, valid until shortly after
//     the deadline of the run. Its URI SAN names the namespace, Job and ID of the
//     run, so a certificate can only report the result of its own run.
//   - The certificate, its key and the CA certificate are in the input Secret of the
//     run, next to the run input.
//   - The operator stores a reported result in a Secret owned by the Job of the run.
//     Any replica can receive it, and the controller reads it once the Job ends.
//     A result is stored once: a second report of the same run is rejected.
const (
	// resultsMethod is the full name of the gRPC method a runner reports with.
	resultsMethod = "/atlasgo.operator.v1.RunResults/Report"
	// runnerCertFile, runnerKeyFile and runnerCAFile are the keys of the client
	// certificate, its key and the CA certificate in the input Secret of a run.
	runnerCertFile = "tls.crt"
	runnerKeyFile  = "tls.key"
	runnerCAFile   = "ca.crt"
	// resultFile is the key of the result in the result Secret of a run.
	resultFile = "result.json"
	// maxResultSize limits the size of a result message received over gRPC.
	maxResultSize = 4 << 20
	// maxStoredResult limits the size of a stored result, well under the 1 MiB
	// limit of a Secret. Results of the runner are much smaller, as it truncates
	// the messages it reports.
	maxStoredResult = 512 << 10
	// serverCertValidity is the validity of the certificate of the results
	// endpoint. It is renewed at half of it.
	serverCertValidity = 90 * 24 * time.Hour
	// runIdentityScheme and runIdentityHost form the URI SAN of a run certificate.
	runIdentityScheme = "atlasgo"
	runIdentityHost   = "runner"
)

type (
	// RunnerPKI issues the certificates of the results endpoint and of the runs.
	RunnerPKI struct {
		cert *x509.Certificate
		key  crypto.Signer
		pem  []byte
	}
	// runIdentity is the identity of a run, carried by its client certificate.
	runIdentity struct {
		Namespace, Job, RunID string
	}
	// ResultsServer receives the results of the runs. It runs on every replica of
	// the operator, as it only stores the results it receives.
	ResultsServer struct {
		addr   string
		tls    *tls.Config
		client client.Client
		reader client.Reader
		scheme *runtime.Scheme
	}
	// reportResponse is the response of the Report method.
	reportResponse struct{}
	// resultsService is the handler type of the results service.
	resultsService interface{}
	// jsonCodec encodes gRPC messages as JSON, so the results service needs no
	// generated code. It is selected with the "json" content subtype.
	jsonCodec struct{}
)

func init() {
	encoding.RegisterCodec(jsonCodec{})
}

func (jsonCodec) Marshal(v any) ([]byte, error)   { return json.Marshal(v) }
func (jsonCodec) Unmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
func (jsonCodec) Name() string                    { return "json" }

// NeedLeaderElection implements manager.LeaderElectionRunnable: every replica
// serves the results endpoint.
func (s *ResultsServer) NeedLeaderElection() bool { return false }

// runIdentityOf returns the identity of the run of the given Job.
func runIdentityOf(job *batchv1.Job) runIdentity {
	return runIdentity{Namespace: job.Namespace, Job: job.Name, RunID: job.Labels[labelRunID]}
}

func (id runIdentity) String() string {
	return id.Namespace + "/" + id.Job + " (run " + id.RunID + ")"
}

// uri returns the URI SAN of the client certificate of the run.
func (id runIdentity) uri() *url.URL {
	return &url.URL{Scheme: runIdentityScheme, Host: runIdentityHost, Path: "/" + id.Namespace + "/" + id.Job + "/" + id.RunID}
}

// resultSecretName returns the name of the Secret holding the result of a Job.
func resultSecretName(job string) string {
	return job + "-result"
}

func newKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

func encodeKey(k *ecdsa.PrivateKey) ([]byte, error) {
	b, err := x509.MarshalECPrivateKey(k)
	return pemBlock("EC PRIVATE KEY", b), err
}

func newSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

func pemBlock(typ string, b []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})
}

func certPool(caPEM []byte) *x509.CertPool {
	p := x509.NewCertPool()
	p.AppendCertsFromPEM(caPEM)
	return p
}

// CAPEM returns the CA certificate, in PEM.
func (p *RunnerPKI) CAPEM() []byte {
	return p.pem
}

// parseRunIdentity returns the run identity of a client certificate.
func parseRunIdentity(cert *x509.Certificate) (runIdentity, error) {
	for _, u := range cert.URIs {
		if u.Scheme != runIdentityScheme || u.Host != runIdentityHost {
			continue
		}
		parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
		if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
			break
		}
		return runIdentity{Namespace: parts[0], Job: parts[1], RunID: parts[2]}, nil
	}
	return runIdentity{}, errors.New("the client certificate carries no run identity")
}

// LoadOrCreateRunnerPKI loads the CA of the runner certificates from the given
// Secret, creating it on first use.
func LoadOrCreateRunnerPKI(ctx context.Context, c client.Client, key types.NamespacedName) (*RunnerPKI, error) {
	for range 2 {
		s := &corev1.Secret{}
		switch err := c.Get(ctx, key, s); {
		case err == nil:
			return parseRunnerPKI(s.Data[corev1.TLSCertKey], s.Data[corev1.TLSPrivateKeyKey])
		case !apierrors.IsNotFound(err):
			return nil, fmt.Errorf("reading the runner CA: %w", err)
		}
		certPEM, keyPEM, err := newCA()
		if err != nil {
			return nil, err
		}
		s = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			Type:       corev1.SecretTypeTLS,
			Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
		}
		switch err := c.Create(ctx, s); {
		case err == nil:
			return parseRunnerPKI(certPEM, keyPEM)
		case !apierrors.IsAlreadyExists(err):
			return nil, fmt.Errorf("creating the runner CA: %w", err)
		}
		// Another replica created it first: load it.
	}
	return nil, errors.New("unable to load the runner CA")
}

// newCA returns a new CA certificate and key, in PEM.
func newCA() (certPEM, keyPEM []byte, err error) {
	k, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	serial, err := newSerial()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "atlas-operator runner CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err = encodeKey(k)
	return pemBlock("CERTIFICATE", der), keyPEM, err
}

// parseRunnerPKI returns the PKI of the given CA certificate and key, in PEM.
func parseRunnerPKI(certPEM, keyPEM []byte) (*RunnerPKI, error) {
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("invalid runner CA: %w", err)
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("invalid runner CA: %w", err)
	}
	key, ok := pair.PrivateKey.(crypto.Signer)
	if !ok || !cert.IsCA {
		return nil, errors.New("invalid runner CA")
	}
	return &RunnerPKI{cert: cert, key: key, pem: certPEM}, nil
}

// issue issues a certificate signed by the CA.
func (p *RunnerPKI) issue(tpl *x509.Certificate) (tls.Certificate, []byte, []byte, error) {
	k, err := newKey()
	if err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	if tpl.SerialNumber, err = newSerial(); err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	tpl.NotBefore = time.Now().Add(-5 * time.Minute)
	tpl.KeyUsage = x509.KeyUsageDigitalSignature
	der, err := x509.CreateCertificate(rand.Reader, tpl, p.cert, &k.PublicKey, p.key)
	if err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	keyPEM, err := encodeKey(k)
	if err != nil {
		return tls.Certificate{}, nil, nil, err
	}
	certPEM := pemBlock("CERTIFICATE", der)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	return pair, certPEM, keyPEM, err
}

// ServerTLS returns the TLS configuration of the results endpoint, serving the
// given DNS names and IP addresses and requiring a run certificate. The server
// certificate is renewed while the operator runs.
func (p *RunnerPKI) ServerTLS(hosts []string) (*tls.Config, error) {
	sc := &serverCert{pki: p, hosts: hosts}
	if _, err := sc.get(nil); err != nil {
		return nil, err
	}
	return &tls.Config{
		GetCertificate: sc.get,
		ClientAuth:     tls.RequireAndVerifyClientCert,
		ClientCAs:      certPool(p.pem),
		MinVersion:     tls.VersionTLS13,
	}, nil
}

// serverCert issues the certificate of the results endpoint, and renews it.
type serverCert struct {
	pki     *RunnerPKI
	hosts   []string
	mu      sync.Mutex
	cert    *tls.Certificate
	renewAt time.Time
}

// get returns the current server certificate. It implements tls.Config.GetCertificate.
func (s *serverCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cert != nil && time.Now().Before(s.renewAt) {
		return s.cert, nil
	}
	tpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "atlas-operator results"},
		NotAfter:    time.Now().Add(serverCertValidity),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range s.hosts {
		if ip := net.ParseIP(h); ip != nil {
			tpl.IPAddresses = append(tpl.IPAddresses, ip)
		} else {
			tpl.DNSNames = append(tpl.DNSNames, h)
		}
	}
	pair, _, _, err := s.pki.issue(tpl)
	switch {
	case err != nil && s.cert != nil:
		// Keep serving the current certificate, valid for another half of its validity.
		return s.cert, nil
	case err != nil:
		return nil, err
	}
	s.cert, s.renewAt = &pair, time.Now().Add(serverCertValidity/2)
	return s.cert, nil
}

// runCertificate issues the client certificate of a run, valid until notAfter.
func (p *RunnerPKI) runCertificate(id runIdentity, notAfter time.Time) (certPEM, keyPEM []byte, err error) {
	_, certPEM, keyPEM, err = p.issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: "atlas-runner " + id.RunID},
		NotAfter:    notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:        []*url.URL{id.uri()},
	})
	return certPEM, keyPEM, err
}

// NewResultsServer returns the results server, listening on addr.
func NewResultsServer(addr string, tlsConfig *tls.Config, c client.Client, reader client.Reader, scheme *runtime.Scheme) *ResultsServer {
	return &ResultsServer{addr: addr, tls: tlsConfig, client: c, reader: reader, scheme: scheme}
}

// Start serves the results endpoint until ctx is done. It implements manager.Runnable.
func (s *ResultsServer) Start(ctx context.Context) error {
	lis, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	return s.serve(ctx, lis)
}

func (s *ResultsServer) serve(ctx context.Context, lis net.Listener) error {
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(s.tls)),
		grpc.MaxRecvMsgSize(maxResultSize),
		grpc.ConnectionTimeout(10*time.Second),
	)
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: "atlasgo.operator.v1.RunResults",
		HandlerType: (*resultsService)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Report",
			Handler: func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				out := &SchemaRunResult{}
				if err := dec(out); err != nil {
					return nil, status.Error(codes.InvalidArgument, "invalid result")
				}
				id, err := peerRunIdentity(ctx)
				if err != nil {
					return nil, status.Error(codes.Unauthenticated, err.Error())
				}
				if err := s.report(ctx, id, out); err != nil {
					return nil, err
				}
				return &reportResponse{}, nil
			},
		}},
	}, s)
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
	}()
	log.FromContext(ctx).Info("serving the results of runner pods", "address", lis.Addr().String())
	return srv.Serve(lis)
}

// peerRunIdentity returns the run identity of the verified client certificate of
// the caller.
func peerRunIdentity(ctx context.Context) (runIdentity, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return runIdentity{}, errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.VerifiedChains) == 0 || len(info.State.VerifiedChains[0]) == 0 {
		return runIdentity{}, errors.New("no verified client certificate")
	}
	return parseRunIdentity(info.State.VerifiedChains[0][0])
}

// report stores the result reported by the run with the given identity.
func (s *ResultsServer) report(ctx context.Context, id runIdentity, out *SchemaRunResult) error {
	if out.RunID != id.RunID {
		return status.Error(codes.PermissionDenied, "the result belongs to another run")
	}
	job := &batchv1.Job{}
	switch err := s.reader.Get(ctx, types.NamespacedName{Namespace: id.Namespace, Name: id.Job}, job); {
	case apierrors.IsNotFound(err):
		return status.Error(codes.NotFound, "the Job of the run is not found")
	case err != nil:
		return status.Error(codes.Unavailable, "reading the Job of the run")
	case job.Labels[labelRunID] != id.RunID:
		return status.Error(codes.PermissionDenied, "the Job belongs to another run")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return status.Error(codes.InvalidArgument, "invalid result")
	}
	if buf.Len() > maxStoredResult {
		return status.Error(codes.InvalidArgument, "the result is too large")
	}
	b := buf.Bytes()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resultSecretName(job.Name),
			Namespace: job.Namespace,
			Labels:    map[string]string{labelRunID: id.RunID, "app.kubernetes.io/managed-by": "atlas-operator"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{resultFile: b},
	}
	if err := controllerutil.SetOwnerReference(job, secret, s.scheme); err != nil {
		return status.Error(codes.Internal, "setting the owner of the result")
	}
	switch err := s.client.Create(ctx, secret); {
	case apierrors.IsAlreadyExists(err):
		return status.Error(codes.AlreadyExists, "the run already reported its result")
	case apierrors.IsInvalid(err), apierrors.IsRequestEntityTooLargeError(err), apierrors.IsBadRequest(err):
		// Retrying cannot store it.
		log.FromContext(ctx).Error(err, "unable to store the result of a run", "run", id.String())
		return status.Error(codes.InvalidArgument, "the result cannot be stored")
	case err != nil:
		log.FromContext(ctx).Error(err, "unable to store the result of a run", "run", id.String())
		return status.Error(codes.Unavailable, "storing the result")
	}
	log.FromContext(ctx).Info("received the result of a run", "run", id.String())
	return nil
}

// readStoredResult reads the result a run reported, if any.
func readStoredResult(ctx context.Context, r client.Reader, job *batchv1.Job) (*SchemaRunResult, error) {
	s := &corev1.Secret{}
	switch err := r.Get(ctx, types.NamespacedName{Namespace: job.Namespace, Name: resultSecretName(job.Name)}, s); {
	case apierrors.IsNotFound(err):
		return nil, errors.New("the runner reported no result")
	case err != nil:
		return nil, transient(err)
	case !metav1.IsControlledBy(s, job) && !isOwnedBy(s, job):
		return nil, errors.New("the result is not owned by the Job of the run")
	case len(s.Data[resultFile]) > maxStoredResult:
		return nil, errors.New("the result is too large")
	}
	out := &SchemaRunResult{}
	if err := json.Unmarshal(s.Data[resultFile], out); err != nil {
		return nil, fmt.Errorf("decoding the result: %w", err)
	}
	switch id := job.Labels[labelRunID]; {
	case out.Version != runProtocolVersion:
		return nil, fmt.Errorf("unsupported result version %d", out.Version)
	case out.RunID != id || s.Labels[labelRunID] != id:
		return nil, errors.New("the result belongs to another run")
	}
	return out, nil
}

// isOwnedBy reports whether obj has an owner reference to owner.
func isOwnedBy(obj, owner metav1.Object) bool {
	for _, r := range obj.GetOwnerReferences() {
		if r.UID == owner.GetUID() && r.Name == owner.GetName() {
			return true
		}
	}
	return false
}

// ReportRunResult sends the result of a run to the operator, using the client
// certificate of the run in dir. It retries until ctx is done.
func ReportRunResult(ctx context.Context, dir, addr string, out *SchemaRunResult) error {
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, runnerCertFile), filepath.Join(dir, runnerKeyFile))
	if err != nil {
		return fmt.Errorf("loading the run certificate: %w", err)
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, runnerCAFile))
	if err != nil {
		return fmt.Errorf("loading the CA certificate: %w", err)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid results address %q: %w", addr, err)
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pair},
		RootCAs:      certPool(caPEM),
		ServerName:   host,
		MinVersion:   tls.VersionTLS13,
	})))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	for delay := time.Second; ; delay = min(2*delay, 15*time.Second) {
		err = conn.Invoke(ctx, resultsMethod, out, &reportResponse{}, grpc.CallContentSubtype(jsonCodec{}.Name()), grpc.WaitForReady(true))
		switch status.Code(err) {
		case codes.OK, codes.AlreadyExists:
			// AlreadyExists: an earlier attempt stored it, and its response was lost.
			return nil
		case codes.Unavailable, codes.DeadlineExceeded, codes.ResourceExhausted, codes.Aborted:
		default:
			return err
		}
		log.FromContext(ctx).Info("retrying to report the result", "error", err.Error())
		select {
		case <-ctx.Done():
			return fmt.Errorf("reporting the result: %w", err)
		case <-time.After(delay):
		}
	}
}

// ReadRunInput reads the input of a run from the given file.
func ReadRunInput(path string) (*SchemaRunInput, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	in := &SchemaRunInput{}
	if err := json.Unmarshal(b, in); err != nil {
		return nil, fmt.Errorf("decoding the run input: %w", err)
	}
	return in, nil
}

// FailedRunResult returns the result of a run that could not run.
func FailedRunResult(runID string, err error) *SchemaRunResult {
	return &SchemaRunResult{Version: runProtocolVersion, RunID: runID, Error: err.Error()}
}

// NewRunnerAtlasExec returns the Atlas client of a runner pod. Unlike
// NewAtlasExec, it uses the HOME of the pod: each run has a HOME of its own.
func NewRunnerAtlasExec(dir string, c *Cloud) (AtlasExec, error) {
	cli, err := atlasexec.NewClient(dir, "atlas")
	if err != nil {
		return nil, err
	}
	env := atlasexec.NewOSEnviron()
	if c != nil && c.Token != "" {
		env["ATLAS_TOKEN"] = c.Token
	}
	if err = cli.SetEnv(env); err != nil {
		return nil, err
	}
	return cli, nil
}
