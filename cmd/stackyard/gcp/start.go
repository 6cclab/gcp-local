package gcp

import (
	"cloud.google.com/go/run/apiv2/runpb"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/6cclab/stackyard/pkg/console"
	"github.com/6cclab/stackyard/pkg/containers"
	"github.com/6cclab/stackyard/pkg/gcp/alloydb"
	"github.com/6cclab/stackyard/pkg/gcp/apikeys"
	"github.com/6cclab/stackyard/pkg/gcp/artifactregistry"
	"github.com/6cclab/stackyard/pkg/gcp/bigquery"
	"github.com/6cclab/stackyard/pkg/gcp/bigtable"
	"github.com/6cclab/stackyard/pkg/gcp/billing"
	"github.com/6cclab/stackyard/pkg/gcp/certmanager"
	"github.com/6cclab/stackyard/pkg/gcp/cloudsql"
	"github.com/6cclab/stackyard/pkg/gcp/compute"
	gcpconsole "github.com/6cclab/stackyard/pkg/gcp/console"
	"github.com/6cclab/stackyard/pkg/gcp/database"
	"github.com/6cclab/stackyard/pkg/gcp/dataproc"
	"github.com/6cclab/stackyard/pkg/gcp/datastore"
	"github.com/6cclab/stackyard/pkg/gcp/datastream"
	"github.com/6cclab/stackyard/pkg/gcp/dns"
	"github.com/6cclab/stackyard/pkg/gcp/eventarc"
	"github.com/6cclab/stackyard/pkg/gcp/events"
	"github.com/6cclab/stackyard/pkg/gcp/firebaseauth"
	"github.com/6cclab/stackyard/pkg/gcp/firestore"
	"github.com/6cclab/stackyard/pkg/gcp/functions"
	"github.com/6cclab/stackyard/pkg/gcp/gateway"
	"github.com/6cclab/stackyard/pkg/gcp/gcplocal"
	"github.com/6cclab/stackyard/pkg/gcp/gke"
	"github.com/6cclab/stackyard/pkg/gcp/hierarchy"
	"github.com/6cclab/stackyard/pkg/gcp/hosting"
	"github.com/6cclab/stackyard/pkg/gcp/iam"
	"github.com/6cclab/stackyard/pkg/gcp/iamcheck"
	"github.com/6cclab/stackyard/pkg/gcp/kms"
	"github.com/6cclab/stackyard/pkg/gcp/logging"
	"github.com/6cclab/stackyard/pkg/gcp/memorystore"
	"github.com/6cclab/stackyard/pkg/gcp/monitoring"
	"github.com/6cclab/stackyard/pkg/gcp/netconnectivity"
	"github.com/6cclab/stackyard/pkg/gcp/oidc"
	"github.com/6cclab/stackyard/pkg/gcp/osconfig"
	"github.com/6cclab/stackyard/pkg/gcp/pubsub"
	"github.com/6cclab/stackyard/pkg/gcp/redis"
	"github.com/6cclab/stackyard/pkg/gcp/run"
	"github.com/6cclab/stackyard/pkg/gcp/scheduler"
	"github.com/6cclab/stackyard/pkg/gcp/secretmanager"
	"github.com/6cclab/stackyard/pkg/gcp/serviceusage"
	"github.com/6cclab/stackyard/pkg/gcp/spanner"
	"github.com/6cclab/stackyard/pkg/gcp/storage"
	"github.com/6cclab/stackyard/pkg/gcp/tasks"
	"github.com/6cclab/stackyard/pkg/gcp/vertexai"
	"github.com/6cclab/stackyard/pkg/gcp/vpcaccess"
	"github.com/6cclab/stackyard/pkg/gcp/workflows"
	"github.com/6cclab/stackyard/pkg/local"
)

// lbPortOffset puts load balancers above the service ports: from
// port_base + 100 upwards, one port per forwarding rule.
const lbPortOffset = 100

func newStartCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the emulators in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runUntilStopped(cmd, *configPath)
		},
	}
}

// runUntilStopped runs the stack, and runs again after each operation that
// needed it stopped (see admin.go).
func runUntilStopped(cmd *cobra.Command, configPath string) error {
	ops := &stackOps{}
	ctx, stopMCP := context.WithCancel(cmd.Context())
	defer stopMCP()
	ops.mcpURL = serveMCP(ctx, cmd.ErrOrStderr(), configPath)
	for {
		err := runStart(cmd, configPath, ops)
		q := ops.take()
		if q == nil {
			return err
		}
		if err != nil {
			ops.finish(q, opResult{Error: "gcp-local stopped before the operation ran: " + err.Error()})
			return err
		}
		cfg, err := gcplocal.LoadConfig(configPath)
		if err != nil {
			return err
		}
		res := applyOp(cmd.Context(), cfg, q.req)
		ops.finish(q, res)
		if res.Error != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Couldn't %s: %s\n", q.req, res.Error)
		}
	}
}

func runStart(cmd *cobra.Command, configPath string, ops *stackOps) error {
	out := cmd.OutOrStdout()
	cfg, err := gcplocal.LoadConfig(configPath)
	if err != nil {
		return err
	}
	cfg.UseProjectNumbers()
	if rs, err := readRunState(); err == nil && rs.running() {
		return fmt.Errorf("gcp-local is already running (pid %d). Stop it with `stackyard gcp stop`", rs.PID)
	}
	// The run state file goes last, after every service and container has
	// stopped: stop takes its removal to mean the stack has stopped. So this
	// defer comes before the services' Close defers, which run first.
	ownsRunState := false
	defer func() {
		if ownsRunState {
			removeRunState()
		}
	}()

	store, err := storage.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open Cloud Storage state: %w", err)
	}
	defer store.Close()
	ps, err := pubsub.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open Pub/Sub state: %w", err)
	}
	closePubSub := sync.OnceFunc(func() { ps.Close() })
	defer closePubSub()
	logs, err := logging.Open(cfg.StateDir, logging.Options{PubSub: ps, Storage: store})
	if err != nil {
		return fmt.Errorf("open Cloud Logging state: %w", err)
	}
	closeLogging := sync.OnceFunc(func() { logs.Close() })
	defer closeLogging()
	loggingHandler, err := logs.Handler()
	if err != nil {
		return err
	}
	// Services log only when Cloud Logging runs, so nothing is kept that
	// can't be read.
	var logWriter logging.Writer
	if cfg.Services["logging"].Enabled {
		logWriter = logs
	}
	metrics, err := monitoring.Open(cfg.StateDir, monitoring.Options{Logs: logs, Entries: logs, LogWriter: logWriter, PubSub: ps})
	if err != nil {
		return fmt.Errorf("open Cloud Monitoring state: %w", err)
	}
	defer metrics.Close()
	var recordMetric gcplocal.MetricRecorder
	if cfg.Services["monitoring"].Enabled {
		recordMetric = metrics.Record
		ps.SetMetrics(recordMetric)
		metrics.AddSampler(ps.MonitoringSamples)
	}
	monitoringHandler, err := metrics.Handler()
	if err != nil {
		return err
	}
	psHandler, err := ps.Handler()
	if err != nil {
		return err
	}
	secrets, err := secretmanager.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open Secret Manager state: %w", err)
	}
	defer secrets.Close()
	secrets.SetProjectNumbers(!cfg.SecretManager.ProjectIDs)
	if cfg.Services["pubsub"].Enabled {
		secrets.SetPublisher(ps) // notifications to a secret's topics
	}
	secrets.Start() // expiry, rotation and scheduled destruction
	secretsHandler, err := secrets.Handler()
	if err != nil {
		return err
	}
	accounts, err := iam.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open IAM state: %w", err)
	}
	defer accounts.Close()
	iamHandler, err := accounts.Handler()
	if err != nil {
		return err
	}
	// Task and job OIDC tokens are signed with a key gcp-local keeps, and
	// the gateway serves its public half at /oauth2/v3/certs.
	idSigner, err := oidc.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open the OIDC signing key: %w", err)
	}
	accounts.SetIDTokens(idSigner)
	ps.SetIDTokens(idSigner)
	// Folders, the organization and Cloud Identity groups.
	hier := hierarchy.Open(hierarchy.Options{StateDir: cfg.StateDir, Organization: cfg.Organization})
	defer hier.Close()
	logs.SetRouting(hier.Ancestors, nil)
	accounts.SetHierarchy(hier)
	usage := serviceusage.Open(cfg.StateDir)
	defer usage.Close()
	enforce := newEnforcement(cfg, store, accounts, hier, usage.Enabled)
	if enforce.on {
		ps.SetExportAuthorizer(enforce.pubsubExportAllowed)
		logs.SetRouting(hier.Ancestors, enforce.loggingSinkAllowed)
		// Dead letters are forwarded as the project's Pub/Sub service agent.
		ps.SetDeadLetterCheck(enforce.guard.Allowed)
	}
	defer func() { closePubSub(); enforce.Close() }()
	if cfg.Services["pubsub"].Enabled {
		// Bucket notifications publish to Pub/Sub.
		store.SetNotifier(ps, cfg.Services["storage"].EndpointURL())
	}
	runInternalKey := rand.Text()
	functionsURL := cfg.Services["functions"].EndpointURL()
	eventarcURL := cfg.Services["eventarc"].EndpointURL()
	internalClient := func(client *http.Client) *http.Client {
		return run.InternalClient(client, runInternalKey, cfg.Services["run"].EndpointURL(), functionsURL, eventarcURL)
	}
	docker := &containers.Docker{Builder: os.Getenv(envFunctionsBuilder)}
	var fsTriggers functions.Firestore
	var fsHandler http.Handler
	var fsSvc *firestore.Service
	if cfg.Services["firestore"].Enabled || cfg.Services["datastore"].Enabled {
		// The emulator posts trigger events to the Firestore port, which
		// passes them to functions and Eventarc triggers.
		fsOpts := firestore.Options{Runtime: docker, RulesGuard: enforce.guard, EventClient: internalClient(&http.Client{Timeout: 5 * time.Minute}), Tokens: enforce.tokens, SkipIndexChecks: !cfg.Firestore.IndexesRequired(), Image: os.Getenv(envFirestoreImage)}
		if cfg.Services["firestore"].Enabled {
			fsOpts.EventsHost = "host.docker.internal:" + strconv.Itoa(cfg.Services["firestore"].Port)
		}
		if cfg.Services["storage"].Enabled {
			fsOpts.Storage = store
		}
		fs, err := firestore.Open(cfg.StateDir, fsOpts)
		if err != nil {
			return fmt.Errorf("open Firestore state: %w", err)
		}
		defer fs.Close()
		if cfg.Services["firestore"].Enabled {
			if fsHandler, err = fs.Handler(); err != nil {
				return err
			}
		}
		fsTriggers, fsSvc = fs, fs
	}
	// Bigtable and Datastore run Google's emulators in Docker, like Firestore.
	var btSvc *bigtable.Service
	var btHandler http.Handler
	if cfg.Services["bigtable"].Enabled {
		bt, err := bigtable.Open(cfg.StateDir, bigtable.Options{Runtime: docker, Image: os.Getenv(envBigtableImage)})
		if err != nil {
			return fmt.Errorf("open Bigtable state: %w", err)
		}
		defer func() { closePubSub(); bt.Close() }()
		if btHandler, err = bt.Handler(); err != nil {
			return err
		}
		btSvc = bt
		ps.SetBigtable(bt)
	}
	var dsSvc *datastore.Service
	var dsHandler http.Handler
	if cfg.Services["datastore"].Enabled {
		dsOpts := datastore.Options{Runtime: docker, Image: os.Getenv(envDatastoreImage),
			SkipIndexChecks: !cfg.Firestore.IndexesRequired(), Events: fsSvc}
		if cfg.Services["storage"].Enabled {
			dsOpts.Storage = store
		}
		ds, err := datastore.Open(cfg.StateDir, dsOpts)
		if err != nil {
			return fmt.Errorf("open Datastore state: %w", err)
		}
		defer ds.Close()
		if dsHandler, err = ds.Handler(); err != nil {
			return err
		}
		dsSvc = ds
		fsSvc.SetDatastoreSnapshots(ds)
	}
	serviceContainerEnv := containerEnv(cfg)
	if runConfig := cfg.Services["run"]; runConfig.Enabled {
		base := "http://host.docker.internal:" + strconv.Itoa(runConfig.Port)
		serviceContainerEnv["GCP_LOCAL_RUN_INTERNAL_URL"] = run.ContainerEndpoint(base, runInternalKey)
	}
	if cfg.Services["functions"].Enabled {
		base := "http://host.docker.internal:" + strconv.Itoa(cfg.Services["functions"].Port)
		serviceContainerEnv["GCP_LOCAL_FUNCTIONS_INTERNAL_URL"] = run.ContainerEndpoint(base, runInternalKey)
	}
	gw := gateway.New(cfg.StateDir)
	defer gw.Close()
	// The Realtime Database runs Firebase's emulator in Docker. Rules deployed
	// through the gateway apply to it.
	var dbHandler http.Handler
	if cfg.Services["database"].Enabled {
		db, err := database.Open(cfg.StateDir, database.Options{Runtime: docker, Image: os.Getenv(envDatabaseImage), DefaultProject: cfg.DefaultProject,
			Instances: func() []database.Instance {
				var out []database.Instance
				for _, in := range gw.DatabaseInstances() {
					out = append(out, database.Instance{Project: in.Project, Name: in.Name, Rules: in.Rules})
				}
				return out
			}})
		if err != nil {
			return fmt.Errorf("open Realtime Database state: %w", err)
		}
		defer db.Close()
		gw.SetDatabaseRules(db.SetRules)
		dbHandler = db.Handler()
	}
	// Firebase Authentication runs the Firebase CLI's emulator in Docker.
	var authHandler http.Handler
	if cfg.Services["auth"].Enabled {
		fa, err := firebaseauth.Open(cfg.StateDir, firebaseauth.Options{Runtime: docker, Image: os.Getenv(envAuthImage), DefaultProject: cfg.DefaultProject})
		if err != nil {
			return fmt.Errorf("open Firebase Auth state: %w", err)
		}
		defer fa.Close()
		authHandler = fa.Handler()
	}
	fns, err := functions.Open(cfg.StateDir, functions.Options{
		Invoker: enforce.guard, IDTokens: idSigner, InternalKey: runInternalKey,
		RuntimeConfig: gw.RuntimeConfig,
		Metrics:       recordMetric, BaseURL: functionsURL,
		StorageURL:   cfg.Services["storage"].EndpointURL(),
		Runtime:      docker,
		Storage:      store,
		PubSub:       ps,
		Firestore:    fsTriggers,
		Secrets:      secrets,
		ContainerEnv: serviceContainerEnv,
		Logs:         logWriter,
		WrapAPI:      enforce.api("cloudfunctions"),
	})
	if err != nil {
		return fmt.Errorf("open Cloud Run functions state: %w", err)
	}
	var triggers *eventarc.Service
	defer func() {
		fns.Close()
		if triggers != nil {
			triggers.Close()
		}
	}()
	fnsHandler, err := fns.Handler()
	if err != nil {
		return err
	}
	registry, err := artifactregistry.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open Artifact Registry state: %w", err)
	}
	defer registry.Close()
	registry.SetAPIGuard(enforce.api("artifactregistry"))
	registry.SetConnections(registryConnections(enforce, store, secrets, logWriter))
	registryHandler, err := registry.Handler()
	if err != nil {
		return err
	}
	// Created before the services: Cloud Run asks it where the registry
	// listens when it deploys.
	sm := local.NewServerManager(gcplocal.HealthPath)
	registryHost := func() string {
		if !cfg.Services["artifactregistry"].Enabled {
			return ""
		}
		_, port, err := net.SplitHostPort(sm.Addr("artifactregistry"))
		if err != nil {
			return ""
		}
		return "localhost:" + port
	}
	runOpts := run.Options{
		Metrics:           recordMetric,
		InternalKey:       runInternalKey,
		Functions:         fns,
		Invoker:           enforce.guard,
		WrapAPI:           enforce.api("run"),
		IDTokens:          idSigner,
		BucketDirectory:   store.BucketDirectory,
		ReadSource:        store.ReadObject,
		PrepareBuildImage: runBuildImage(registry, registryHost),
		Images:            func(image string) string { return registry.LocalImage(image, registryHost()) },
		BaseURL:           cfg.Services["run"].EndpointURL(),
		Runtime:           docker,
		Secrets:           secrets,
		ContainerEnv:      serviceContainerEnv,
		Logs:              logWriter,
	}
	if cfg.Services["functions"].Enabled {
		runOpts.FunctionHost = fns.ServeHost
	}
	runSvc, err := run.Open(cfg.StateDir, runOpts)
	if err != nil {
		return fmt.Errorf("open Cloud Run state: %w", err)
	}
	defer runSvc.Close()
	runHandler, err := runSvc.Handler()
	if err != nil {
		return err
	}
	// Load balancers reach their backends in-process; a disabled service
	// isn't a backend.
	backends := compute.Backends{}
	if cfg.Services["run"].Enabled {
		backends.Run = run.LoadBalancer(runHandler)
	}
	if cfg.Services["functions"].Enabled {
		backends.Functions = run.LoadBalancer(fnsHandler)
	}
	if cfg.Services["storage"].Enabled {
		backends.Storage, backends.Website = store.MetricsHandler(recordMetric), store.Website
	}
	lbPortBase := 0
	if cfg.PortBase > 0 {
		lbPortBase = cfg.PortBase + lbPortOffset
	}
	var computeHandler http.Handler
	certificates := certmanager.Open(cfg.StateDir, nil)
	defer certificates.Close()
	var lbs *compute.Service
	if cfg.Services["compute"].Enabled {
		vm := compute.VMOptions{Monitoring: metrics, Logs: logWriter, Account: accounts.Account, Tokens: enforce.tokens}
		if vm.Tokens == nil {
			vm.Tokens = iamcheck.NewTokens(nil, nil)
		}
		if cfg.Services["storage"].Enabled {
			vm.ReadObject = store.ReadObject
		}
		if cfg.Compute.VMContainers != "off" {
			probe, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if docker.Available(probe) == nil {
				vm.Runtime = docker
			}
			cancel()
		}
		lbs, err = compute.Open(cfg.StateDir, compute.Options{
			Metrics: recordMetric, Identity: idSigner, FirewallAncestors: hier.Ancestors, HierarchyExists: hier.Exists,
			Backends: backends, ListenHost: cfg.Services["compute"].Listen, PortBase: lbPortBase, VM: vm, CertificateMap: certificates.TLSCertificates,
		})
		if err != nil {
			return fmt.Errorf("open load balancer state: %w", err)
		}
		defer lbs.Close()
		if computeHandler, err = lbs.Handler(); err != nil {
			return err
		}
	}
	metrics.SetUptimeResolver(func(ctx context.Context, project string, resource *monitoredres.MonitoredResource, port int32) []string {
		labels := resource.GetLabels()
		if labels["project_id"] != "" {
			project = labels["project_id"]
		}
		switch resource.GetType() {
		case "cloud_run_revision":
			if cfg.Services["run"].Enabled {
				name := "projects/" + project + "/locations/" + labels["location"] + "/services/" + labels["service_name"]
				if service, err := runSvc.GetService(ctx, &runpb.GetServiceRequest{Name: name}); err == nil {
					return []string{service.GetUri()}
				}
			}
		case "gce_instance":
			if lbs != nil {
				if address := lbs.MonitoringInstanceAddress(ctx, project, labels["zone"], labels["instance_id"], port); address != "" {
					return []string{address}
				}
			}
		case "https_lb_rule":
			if lbs != nil {
				for _, lb := range lbs.LoadBalancers(project) {
					if lb.ForwardingRule == labels["forwarding_rule_name"] {
						return []string{lb.URL}
					}
				}
			}
		}
		return nil
	})
	keys, err := kms.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open Cloud KMS state: %w", err)
	}
	defer func() { closePubSub(); closeLogging(); keys.Close() }()
	// Buckets and objects name Cloud KMS keys that must exist there.
	store.SetKeys(keys)
	ps.SetKeys(keys)
	logs.SetKeys(keys)
	ps.SetStorage(exportStore{store}) // Cloud Storage subscriptions' objects
	kmsHandler, err := keys.Handler()
	if err != nil {
		return err
	}
	queues, err := tasks.Open(cfg.StateDir, tasks.Options{Client: internalClient(&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}), IDTokens: idSigner, Logs: logWriter, Keys: keys})
	if err != nil {
		return fmt.Errorf("open Cloud Tasks state: %w", err)
	}
	defer queues.Close()
	if recordMetric != nil {
		metrics.AddSampler(queues.MonitoringSamples)
	}
	tasksHandler, err := queues.Handler()
	if err != nil {
		return err
	}
	schedOpts := scheduler.Options{Client: internalClient(&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}), IDTokens: idSigner}
	ps.PushClient = internalClient(ps.PushClient)
	if cfg.Services["pubsub"].Enabled {
		schedOpts.PubSub = ps
	}
	cron, err := scheduler.Open(cfg.StateDir, schedOpts)
	if err != nil {
		return fmt.Errorf("open Cloud Scheduler state: %w", err)
	}
	defer cron.Close()
	schedulerHandler, err := cron.Handler()
	if err != nil {
		return err
	}
	// Workflows reach gcp-local's own services through their ports (the
	// googleapis connectors), and write to Cloud Logging when it runs.
	endpoints := map[string]string{}
	for name, sc := range cfg.Services {
		if sc.Enabled {
			endpoints[name] = sc.EndpointURL()
		}
	}
	flows, err := workflows.Open(cfg.StateDir, workflows.Options{Endpoints: endpoints, Logs: logWriter, Client: internalClient(enforce.client()),
		ConnectorToken: enforce.workflowToken(), CallbackGuard: enforce.guard})
	if err != nil {
		return fmt.Errorf("open Cloud Workflows state: %w", err)
	}
	defer flows.Close()
	workflowsHandler, err := flows.Handler()
	if err != nil {
		return err
	}
	zones, err := dns.Open(cfg.StateDir, nil)
	if err != nil {
		return fmt.Errorf("open Cloud DNS state: %w", err)
	}
	defer zones.Close()
	// Without Compute there are no networks to check names against, so DNS
	// keeps the networks it is given.
	dnsOptions := dns.Options{ClientLocation: cfg.DNS.ClientLocation}
	if lbs != nil {
		dnsOptions.NetworkExists = lbs.DNSNetworkExists
		dnsOptions.ClientNetwork = lbs.DNSClientNetwork
		dnsOptions.LoadBalancerHealthy = func(t dns.LoadBalancerTarget) bool {
			return lbs.DNSLoadBalancerHealthy(t.Project, t.Region, t.IPAddress, t.Port, t.IPProtocol, t.NetworkURL)
		}
	}
	zones.Configure(dnsOptions)
	var gkeSvc *gke.Service
	var gkeHandler http.Handler
	if cfg.Services["gke"].Enabled {
		gkeRuntime := gke.NewDocker(docker, cfg.StateDir, gke.TokenAuthorizer{Tokens: enforce.tokens, Guard: enforce.guard})
		tokens := enforce.tokens
		if tokens == nil {
			tokens = iamcheck.NewTokens(nil, nil)
		}
		gkeRuntime.SetWorkloadIdentity(gke.WorkloadIdentity{Tokens: tokens, Policy: accounts.GetIamPolicy})
		gkeRuntime.SetIngressCompute(lbs)
		gkeSvc, err = gke.Open(cfg.StateDir, gkeRuntime, cfg.GKE.MaxNodesPerPool, nil)
		if err != nil {
			return err
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := gkeSvc.Close(ctx); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "Stop GKE:", err)
			}
		}()
		if computeHandler != nil {
			computeHandler = gkeSvc.ComputeHandler(computeHandler)
		}
		gkeHandler, err = gkeSvc.Handler()
		if err != nil {
			return err
		}
	}
	var eventarcFirestore eventarc.Firestore
	if fsSvc != nil {
		eventarcFirestore = fsSvc
	}
	var clusters eventarc.Clusters
	if gkeSvc != nil {
		clusters = gkeSvc
	}
	triggers, err = eventarc.Open(cfg.StateDir, eventarc.Options{
		BaseURL:        eventarcURL,
		ManagedIngress: func(r *http.Request) bool { return !enforce.on || run.IsInternal(r, runInternalKey) },
		Function:       fns.DeliverEvent,
		Events:         events.Plumbing{PubSub: ps, Storage: store},
		Firestore:      eventarcFirestore,
		Run:            runSvc,
		Executions:     flows,
		Functions:      fns,
		Clusters:       clusters,
		Client:         internalClient(&http.Client{Timeout: 10 * time.Minute}),
		WrapAPI:        enforce.api("eventarc"),
	})
	if err != nil {
		return fmt.Errorf("open Eventarc state: %w", err)
	}
	fns.SetEventarc(triggers) // closed with fns, above
	eventarcHandler, err := triggers.Handler()
	if err != nil {
		return err
	}
	var redisSvc *redis.Service
	var redisHandler http.Handler
	if cfg.Services["redis"].Enabled {
		redisOpts := redis.Options{Runtime: docker, EnforceIAM: enforce.on}
		if cfg.Services["storage"].Enabled {
			redisOpts.Storage = store
		}
		if cfg.Services["kms"].Enabled {
			redisOpts.Keys = keys
		}
		if lbs != nil {
			redisOpts.CheckNetwork = lbs.CheckServiceNetwork
		}
		if redisSvc, err = redis.Open(cfg.StateDir, redisOpts); err != nil {
			return fmt.Errorf("open Memorystore state: %w", err)
		}
		defer redisSvc.Close()
		if redisHandler, err = redisSvc.Handler(); err != nil {
			return err
		}
	}
	var sqlHandler http.Handler
	var sqlSvc *cloudsql.Service
	if cfg.Services["sql"].Enabled {
		sqlOptions := cloudsql.Options{Runtime: docker, Tokens: enforce.tokens, ConnectorAddress: cfg.CloudSQL.ConnectorAddress, AllowDeletedNameReuse: cfg.CloudSQL.AllowDeletedNameReuse}
		if cfg.Services["storage"].Enabled {
			sqlOptions.Storage = store
		}
		if enforce.on {
			sqlOptions.Allowed = func(member, permission, resource string) bool {
				return enforce.guard.Check(iamcheck.Principal{Member: member}, permission, resource, []string{"instances"}) == nil
			}
		}
		if lbs != nil {
			sqlOptions.PrivateRange = lbs.SQLPrivateRange
		}
		sqlSvc, err = cloudsql.Open(cfg.StateDir, sqlOptions)
		if err != nil {
			return fmt.Errorf("open Cloud SQL state: %w", err)
		}
		defer sqlSvc.Close()
		if _, err := sqlSvc.ListenConnectors(net.JoinHostPort(cfg.Services["sql"].Listen, strconv.Itoa(cfg.CloudSQL.ConnectorPort))); err != nil {
			return fmt.Errorf("start Cloud SQL connector listener: %w", err)
		}
		if sqlHandler, err = sqlSvc.Handler(); err != nil {
			return err
		}
	}
	var alloydbHandler http.Handler
	var alloydbSvc *alloydb.Service
	if cfg.Services["alloydb"].Enabled {
		alloydbOptions := alloydb.Options{Runtime: docker, Tokens: enforce.tokens}
		if cfg.Services["storage"].Enabled {
			alloydbOptions.Storage = store
		}
		if enforce.on {
			alloydbOptions.Allowed = func(member, permission, resource string) bool {
				return enforce.guard.Check(iamcheck.Principal{Member: member}, permission, resource, []string{"clusters", "instances"}) == nil
			}
		}
		alloydbSvc, err = alloydb.Open(cfg.StateDir, alloydbOptions)
		if err != nil {
			return fmt.Errorf("open AlloyDB state: %w", err)
		}
		defer alloydbSvc.Close()
		port := os.Getenv("GCP_LOCAL_ALLOYDB_CONNECTOR_PORT")
		if port == "" {
			port = "5433"
		}
		if _, err := alloydbSvc.ListenConnectors(net.JoinHostPort(cfg.Services["alloydb"].Listen, port)); err != nil {
			return fmt.Errorf("start AlloyDB connector listener: %w", err)
		}
		if alloydbHandler, err = alloydbSvc.Handler(); err != nil {
			return err
		}
	}
	var bqSvc *bigquery.Service
	var bqHandler http.Handler
	if cfg.Services["bigquery"].Enabled {
		// The emulators reach Cloud Storage (load and extract jobs) through
		// BigQuery's own port, which mends CSV loads on the way.
		env := map[string]string{"STORAGE_EMULATOR_HOST": "http://host.docker.internal:" + strconv.Itoa(cfg.Services["bigquery"].Port)}
		opts := bigquery.Options{Runtime: docker, Image: os.Getenv(envBigQueryImage), Env: env, Client: enforce.client(10 * time.Minute)}
		if enforce.on {
			opts.TransferCaller = enforce.guard.BigQueryTransferCaller
		}
		if bqSvc, err = bigquery.Open(cfg.StateDir, opts); err != nil {
			return fmt.Errorf("open BigQuery state: %w", err)
		}
		defer func() { closePubSub(); closeLogging(); bqSvc.Close() }()
		bqHandler = bqSvc
		logs.SetBigQuery(bqSvc) // Logging's sinks to BigQuery
		bqSvc.SetLinkedDatasets(logs.LinkedDatasets)
		ps.SetBigQuery(bqSvc) // Pub/Sub's BigQuery subscriptions
	}
	var spannerSvc *spanner.Service
	var spannerHandler http.Handler
	if cfg.Services["spanner"].Enabled {
		if spannerSvc, err = spanner.Open(cfg.StateDir, spanner.Options{Runtime: docker, Image: os.Getenv(envSpannerImage)}); err != nil {
			return fmt.Errorf("open Spanner state: %w", err)
		}
		defer spannerSvc.Close()
		if spannerHandler, err = spannerSvc.Handler(); err != nil {
			return err
		}
	}
	if lbs != nil {
		gw.Mount("iap", lbs.IAPHandler())
	}
	gw.SetHierarchy(hier)
	billOptions := billing.Options{Ancestors: hier.Ancestors, Dataset: cfg.Billing.ExportDataset}
	if cfg.Services["pubsub"].Enabled {
		billOptions.Publish = billingPublisher(ps, enforce)
	}
	if cfg.Services["storage"].Enabled {
		billOptions.Sources = append(billOptions.Sources, store)
	}
	if cfg.Services["run"].Enabled {
		billOptions.Sources = append(billOptions.Sources, runSvc)
	}
	if lbs != nil {
		billOptions.Sources = append(billOptions.Sources, lbs)
	}
	if sqlSvc != nil {
		billOptions.Sources = append(billOptions.Sources, sqlSvc)
	}
	if billOptions.Dataset != "" {
		if bqSvc == nil {
			return errors.New("billing.export_dataset requires BigQuery to be enabled")
		}
		if err := billing.ValidateExportDataset(billOptions.Dataset); err != nil {
			return err
		}
		billOptions.Export = billingExporter(bqSvc)
	}
	bill, err := billing.OpenWithOptions(cfg.StateDir, billOptions)
	if err != nil {
		return fmt.Errorf("open Cloud Billing state: %w", err)
	}
	defer bill.Close()
	billingHandler, err := bill.Handler()
	if err != nil {
		return err
	}
	gw.MountBilling(billingHandler, bill.UnlinkProject)
	gw.Mount("_gcp-local", bill.LocalHandler())
	gw.Mount("cloudbuild", runSvc.BuildHandler())
	gw.Mount("firebase_billing", gw.FirebaseBillingHandler())
	usageHandler, err := usage.Handler()
	if err != nil {
		return err
	}
	if enforce.on {
		usageHandler = enforce.guard.WrapServiceUsage(usageHandler)
	}
	gw.Mount("service_usage", usageHandler)
	certificateHandler, err := certificates.Handler()
	if err != nil {
		return err
	}
	gw.Mount("certificate_manager", enforce.usageOnly(certificateHandler, "certificatemanager", true))
	connectors := vpcaccess.Open(cfg.StateDir, nil)
	defer connectors.Close()
	connectorHandler, err := connectors.Handler()
	if err != nil {
		return err
	}
	gw.Mount("vpc_access", enforce.usageOnly(connectorHandler, "vpcaccess", true))
	apiKeys := apikeys.Open(cfg.StateDir, nil)
	defer apiKeys.Close()
	apiKeysHandler, err := apiKeys.Handler()
	if err != nil {
		return err
	}
	gw.Mount("apikeys", enforce.usageOnly(apiKeysHandler, "apikeys", true))
	valkey := memorystore.Open(cfg.StateDir, nil)
	defer valkey.Close()
	valkeyHandler, err := valkey.Handler()
	if err != nil {
		return err
	}
	gw.Mount("memorystore", enforce.usageOnly(valkeyHandler, "memorystore", true))
	replication := datastream.Open(cfg.StateDir, nil)
	defer replication.Close()
	replicationHandler, err := replication.Handler()
	if err != nil {
		return err
	}
	gw.Mount("datastream", enforce.usageOnly(replicationHandler, "datastream", true))
	patching := osconfig.Open(cfg.StateDir, nil)
	defer patching.Close()
	patchingHandler, err := patching.Handler()
	if err != nil {
		return err
	}
	gw.Mount("os_config", enforce.usageOnly(patchingHandler, "osconfig", true))
	connectivity := netconnectivity.Open(cfg.StateDir, nil)
	defer connectivity.Close()
	connectivityHandler, err := connectivity.Handler()
	if err != nil {
		return err
	}
	gw.Mount("network_connectivity", enforce.usageOnly(connectivityHandler, "networkconnectivity", true))
	gw.Mount("network_connectivityv1", enforce.usageOnly(connectivityHandler, "networkconnectivity", true))
	gw.Mount("oauth_refresh", gateway.RefreshHandler()) // firebase-tools refreshes its sign-in here
	gw.Mount("firebase", gw.FirebaseHandler())
	gw.Mount("service_networking", enforce.usageOnly(gw.ServiceNetworkingHandler(), "servicenetworking", false))
	rulesService := fsSvc
	if rulesService == nil && cfg.Services["storage"].Enabled {
		rulesService, err = firestore.Open(cfg.StateDir, firestore.Options{RulesGuard: enforce.guard})
		if err != nil {
			return fmt.Errorf("open Firebase Rules state: %w", err)
		}
		defer rulesService.Close()
	}
	if rulesService != nil {
		gw.Mount("firebaserules", rulesService.RulesHandler())
	}
	gw.Mount("firebase_extensions", gw.FirebaseExtensionsHandler())
	gw.Mount("runtimeconfig", gw.RuntimeConfigHandler())
	gw.Mount("firebasedatabase", gw.FirebaseDatabaseHandler())
	gw.Mount("firebase_database_rules", gw.FirebaseDatabaseRulesHandler())
	gw.Mount("firebasestorage", gw.FirebaseStorageHandler())
	gw.MountFirebaseHosting(nil, func(w http.ResponseWriter, r *http.Request, project string, target hosting.Rewrite) {
		region, id := target.FunctionRegion, target.Function
		if target.Run != nil {
			region, id = target.Run.Region, target.Run.ServiceID
		}
		if region == "" {
			region = "us-central1"
		}
		if target.Run != nil && cfg.Services["run"].Enabled {
			service, err := runSvc.GetService(r.Context(), &runpb.GetServiceRequest{Name: "projects/" + project + "/locations/" + region + "/services/" + id})
			if err == nil && service != nil {
				if target.Run.Tag != "" {
					id = target.Run.Tag + "---" + id
				}
				req := r.Clone(r.Context())
				req.URL.Path = "/" + project + "/" + region + "/" + id + r.URL.Path
				req.URL.RawPath = ""
				run.LoadBalancer(runHandler).ServeHTTP(w, req)
				return
			}
		}
		if cfg.Services["functions"].Enabled {
			fns.ServeHosting(w, r, project, region, id, target.Run != nil)
			return
		}
		http.NotFound(w, r)
	})
	enforce.mount(gw, idSigner)
	dash := &gcpconsole.Services{}
	// The console shows a disabled service as not running.
	if cfg.Services["storage"].Enabled {
		dash.Storage = store
	}
	if cfg.Services["pubsub"].Enabled {
		dash.PubSub = ps
	}
	if cfg.Services["secretmanager"].Enabled {
		dash.Secrets = secrets
	}
	if cfg.Services["iam"].Enabled {
		dash.IAM = accounts
	}
	if cfg.Services["functions"].Enabled {
		dash.Functions = fns
	}
	if cfg.Services["run"].Enabled {
		dash.Run = runSvc
	}
	dash.Firestore = fsSvc // nil when disabled
	dash.CloudSQL = sqlSvc // nil when disabled
	dash.Compute = lbs
	if cfg.Services["tasks"].Enabled {
		dash.Tasks = queues
	}
	if cfg.Services["scheduler"].Enabled {
		dash.Scheduler = cron
	}
	if cfg.Services["kms"].Enabled {
		dash.KMS = keys
	}
	if cfg.Services["logging"].Enabled {
		dash.Logging = logs
	}
	if cfg.Services["monitoring"].Enabled {
		dash.Monitoring = metrics
	}
	if cfg.Services["eventarc"].Enabled {
		dash.Eventarc = triggers
	}
	dash.Spanner = spannerSvc // nil when disabled
	dash.BigQuery = bqSvc     // nil when disabled
	dash.Workflows = flows
	dash.AlloyDB = alloydbSvc // nil when disabled
	dash.Bigtable, dash.Datastore = btSvc, dsSvc
	if cfg.Services["dns"].Enabled {
		dash.DNS = zones
	}
	dash.Redis = redisSvc // nil when disabled
	if cfg.Services["artifactregistry"].Enabled {
		dash.ArtifactRegistry, dash.RegistryHost = registry, registryHost
	}
	ui := &gcpconsole.Console{StateDir: cfg.StateDir, DefaultProject: cfg.DefaultProject, Home: gcplocal.Home(), Services: dash}
	var dataprocHandler http.Handler
	if cfg.Services["dataproc"].Enabled {
		runtime := dataproc.NewDockerRuntime(docker, store, cfg.StateDir, "http://host.docker.internal:"+strconv.Itoa(cfg.Services["storage"].Port))
		svc := dataproc.Open(cfg.StateDir, dataproc.Options{Runtime: runtime, Storage: store, MaxWorkers: cfg.Dataproc.MaxWorkers})
		defer svc.Close()
		dataprocHandler, err = svc.Handler()
		if err != nil {
			return fmt.Errorf("serve Dataproc: %w", err)
		}
	}
	defer metrics.Close() // stop sampling before the services being sampled close
	// The emulators' data planes (documents, sessions, rows) are guarded in
	// the port's proxy: gRPC calls by their method, REST ones by the route
	// the proto annotations give.
	guarded := map[string]http.Handler{}
	for _, g := range []struct {
		name, prefix string
		h            http.Handler
		services     []string
	}{
		{"firestore", "datastore", fsHandler, []string{iamcheck.FirestoreService, "google.firestore.admin.v1.FirestoreAdmin"}},
		{"datastore", "datastore", dsHandler, []string{iamcheck.DatastoreService, "google.datastore.admin.v1.DatastoreAdmin"}},
		{"spanner", "spanner", spannerHandler, []string{iamcheck.SpannerService, "google.spanner.admin.database.v1.DatabaseAdmin", "google.spanner.admin.instance.v1.InstanceAdmin"}},
		{"bigtable", "bigtable", btHandler, nil},
	} {
		h, err := enforce.routes(g.h, g.prefix, g.services...)
		if err != nil {
			return err
		}
		guarded[g.name] = h
	}
	handlers := map[string]http.Handler{
		"dataproc":         enforce.wrap(dataprocHandler),
		"gateway":          gw.WithHosting(ops.mount(billingGateway(gw, ui.Mount(gw)))),
		"storage":          enforce.storage(store.MetricsHandler(recordMetric)),
		"pubsub":           enforce.wrap(psHandler),
		"iam":              enforce.wrap(iamHandler),
		"functions":        fnsHandler,
		"run":              runHandler,
		"firestore":        guarded["firestore"],
		"bigtable":         guarded["bigtable"],
		"datastore":        guarded["datastore"],
		"database":         dbHandler,
		"auth":             authHandler,
		"compute":          enforce.wrap(computeHandler),
		"tasks":            enforce.wrap(tasksHandler),
		"scheduler":        enforce.wrap(schedulerHandler),
		"kms":              enforce.wrap(kmsHandler),
		"artifactregistry": registryHandler,
		"eventarc":         eventarcHandler,
		"logging":          enforce.wrap(loggingHandler),
		"monitoring":       enforce.wrap(monitoringHandler),
		"dns":              enforce.dns(zones.Handler()),
		"secretmanager":    enforce.wrap(secretsHandler),
		"gke":              enforce.wrap(gkeHandler),
		"redis":            enforce.wrap(redisHandler),
		"sql":              enforce.usageOnly(sqlHandler, "sqladmin", true),
		"spanner":          guarded["spanner"],
		"bigquery":         enforce.bigquery(bqHandler),
		"workflows":        enforce.wrap(workflowsHandler),
		"alloydb":          enforce.wrap(alloydbHandler),
		"vertexai":         enforce.usageOnly(vertexai.New(cfg.VertexAI, nil).Handler(), "aiplatform", true),
	}

	audit := logging.Audit{StateDir: cfg.StateDir, Logs: logWriter, Tokens: enforce.tokens}
	if cfg.Services["eventarc"].Enabled {
		audit.OnEntry = triggers.AuditEntry
	}
	var started, notBuilt []string
	for _, name := range gcplocal.ServiceNames {
		sc := cfg.Services[name]
		if !sc.Enabled {
			continue
		}
		h, ok := handlers[name]
		if !ok {
			notBuilt = append(notBuilt, name)
			continue
		}
		// The Google provider's DCL resources retry a 501 for 20 minutes,
		// and before 8.0 its older clients repeat some paths' version.
		h = gcplocal.NotEmulatedFinal(h)
		switch name {
		case "gateway":
			h = gcplocal.OneVersionAfterAPI(h)
		case "storage": // its XML paths are /BUCKET/OBJECT
		default:
			h = gcplocal.OneVersion(h)
		}
		sm.Register(name, sc.Addr(), audit.Wrap(h))
		started = append(started, name)
	}
	sm.OnShutdown("pubsub", ps.EndRequests)
	if len(started) == 0 || started[0] != "gateway" {
		return fmt.Errorf("the gateway is disabled in %s. It has to run: it answers the APIs gcp-local doesn't emulate", configPath)
	}
	if len(started) == 1 {
		return fmt.Errorf("no services to start: every built service is disabled in %s", configPath)
	}

	if err := sm.Listen(); err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return fmt.Errorf("%w\nAnother program is using that port. Stop it, or set port_base in %s or %s to use other ports", err, configPath, gcplocal.EnvPortBase)
		}
		return err
	}

	// Cloud DNS shares its API port with TCP and UDP queries.
	if cfg.Services["dns"].Enabled {
		apiHost, port, _ := net.SplitHostPort(sm.Addr("dns"))
		pcs, err := dns.ListenUDP(context.Background(), cfg.Services["dns"].Listen, port)
		if err != nil {
			return fmt.Errorf("dns: %w\nAnother program is using UDP port %s. Stop it, or set port_base in %s or %s to use other ports", err, port, configPath, gcplocal.EnvPortBase)
		}
		var additional []net.Listener
		for _, pc := range pcs {
			stop, err := zones.ServeUDP(pc)
			if err != nil {
				return fmt.Errorf("dns: %w", err)
			}
			defer stop()

			// The HTTP listener binds one address for a hostname such as localhost.
			// DNS clients can also choose any of the hostname's other addresses.
			host, _, _ := net.SplitHostPort(pc.LocalAddr().String())
			if !net.ParseIP(apiHost).IsUnspecified() && host != apiHost {
				ln, err := net.Listen("tcp", pc.LocalAddr().String())
				if err != nil {
					return fmt.Errorf("dns TCP: %w", err)
				}
				additional = append(additional, ln)
				defer ln.Close()
			}
		}
		var tcp net.Listener
		sm.WrapListener("dns", func(listener net.Listener) net.Listener {
			httpListener, dnsListener := dns.ShareTCP(listener, additional...)
			tcp = dnsListener
			return httpListener
		})
		if tcp == nil {
			return errors.New("dns TCP: the Cloud DNS API has no listener to share")
		}
		stop, err := zones.ServeTCP(tcp)
		if err != nil {
			return fmt.Errorf("dns TCP: %w", err)
		}
		defer stop()
	}

	rs := runState{local.RunState{PID: os.Getpid()}}
	for _, name := range started {
		// Show the configured host with the bound port (they differ when port is 0).
		_, port, _ := net.SplitHostPort(sm.Addr(name))
		rs.Services = append(rs.Services, local.RunningService{Name: name, URL: "http://" + net.JoinHostPort(cfg.Services[name].Listen, port)})
	}
	ui.URLs = map[string]string{}
	for _, s := range rs.Services {
		ui.URLs[s.Name] = s.URL
	}
	ui.URLs["billing"] = ui.URLs["gateway"]
	if bqSvc != nil {
		bqSvc.SetStorageURL(ui.URLs["storage"])
	}
	if ops.mcpURL != "" { // after the console's URLs: it isn't an emulator
		rs.Services = append(rs.Services, local.RunningService{Name: mcpService, URL: ops.mcpURL})
	}
	if err := writeRunState(rs); err != nil {
		return fmt.Errorf("write %s: %w", runStatePath(), err)
	}
	ownsRunState = true

	fmt.Fprintf(out, "gcp-local is running (pid %d). Press Ctrl+C to stop.\n\n", rs.PID)
	for _, s := range rs.Services {
		line := fmt.Sprintf("  %-14s %s", s.Name, s.URL)
		if variable, value, ok := gcplocal.EmulatorHost(s.Name, s.URL); ok {
			line += fmt.Sprintf("    export %s=%s", variable, value)
		}
		fmt.Fprintln(out, line)
	}
	if gw := rs.URL("gateway"); gw != "" {
		fmt.Fprintf(out, "\nConsole: %s%s\n", gw, gcpconsole.Prefix)
	}
	if ops.mcpURL != "" {
		fmt.Fprintf(out, "MCP:     %s/mcp    claude mcp add --transport http stackyard %s/mcp\n", ops.mcpURL, ops.mcpURL)
	}
	if len(notBuilt) > 0 {
		fmt.Fprintf(out, "\nNot built yet: %s\n", strings.Join(notBuilt, ", "))
	}
	if cfg.IAM.Enforce {
		fmt.Fprintf(out, "\nIAM is enforced for the services' APIs, except the few the README lists. Send Authorization: Bearer gcp-local:user:EMAIL (or %s for full access).\n", iamcheck.AdminToken)
	}
	fmt.Fprintf(out, "\nState: %s\n", cfg.StateDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := ctx // by a signal, as against by an operation below
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ops.arm(cfg, cancel)
	defer runBilling(ctx, bill, cmd.ErrOrStderr())()
	// The overview's containers and state size, sampled every 15 seconds,
	// so a container that just started shows soon.
	labels := map[string]string{containers.LabelState: local.StateKey(cfg.StateDir)}
	ui.Metrics = console.NewMetrics(cfg.StateDir, func(ctx context.Context) ([]containers.Stat, error) {
		return docker.Stats(ctx, labels)
	}, time.Now)
	tick := time.NewTicker(console.SampleEvery)
	defer tick.Stop()
	go ui.Metrics.Run(ctx, tick.C)
	if redisSvc != nil {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
					redisSvc.Tick()
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}
	if cfg.Services["storage"].Enabled {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
					if err := store.Tick(); err != nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "Advance Cloud Storage operations:", err)
					}
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}
	if bqSvc != nil {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
					if err := bqSvc.Tick(worker); err != nil && worker.Err() == nil {
						fmt.Fprintln(cmd.ErrOrStderr(), "Advance BigQuery transfers:", err)
					}
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}

	if cfg.Services["logging"].Enabled {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
					logs.Tick()
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}

	if cfg.Services["run"].Enabled || cfg.Services["functions"].Enabled {
		runTick := time.NewTicker(time.Minute)
		defer runTick.Stop()
		go func() {
			for {
				if cfg.Services["run"].Enabled {
					runSvc.Tick(ctx)
				}
				if cfg.Services["functions"].Enabled {
					fns.Tick(ctx)
				}
				select {
				case <-ctx.Done():
					return
				case <-runTick.C:
				}
			}
		}()
	}
	if sqlSvc != nil {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				if err := sqlSvc.Tick(); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "Run Cloud SQL backup schedule:", err)
				}
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}
	if alloydbSvc != nil {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				if err := alloydbSvc.Tick(); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "Run AlloyDB backup schedule:", err)
				}
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}
	if gkeSvc != nil {
		worker, stopWorker := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				if err := gkeSvc.Tick(worker); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "Advance GKE operations:", err)
				}
				select {
				case <-worker.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		defer func() { stopWorker(); <-done }()
	}
	if cfg.Services["artifactregistry"].Enabled {
		// Cleanup policies run once a day per repository; a minute is often
		// enough to notice one is due.
		cleanupTick := time.NewTicker(time.Minute)
		defer cleanupTick.Stop()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-cleanupTick.C:
					if err := registry.Tick(); err != nil {
						fmt.Fprintf(os.Stderr, "run Artifact Registry cleanup policies: %v\n", err)
					}
				}
			}
		}()
	}
	if lbs != nil {
		vmTick := time.NewTicker(100 * time.Millisecond)
		defer vmTick.Stop()
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-vmTick.C:
					if err := lbs.Tick(); err != nil {
						fmt.Fprintf(os.Stderr, "advance Compute instances: %v\n", err)
					}
				}
			}
		}()
	}
	if err := sm.Serve(ctx); err != nil {
		return err
	}
	if what := ops.describe(); what != "" && stopped.Err() == nil {
		fmt.Fprintf(out, "Stopped to %s. Starting again.\n", what)
		return nil
	}
	ops.abandon("gcp-local was stopped before the operation could run.")
	fmt.Fprintln(out, "Stopped.")
	return nil
}

// envFunctionsBuilder overrides the buildpacks builder image functions are
// built with.
const envFunctionsBuilder = "GCP_LOCAL_FUNCTIONS_BUILDER"

// envFirestoreImage replaces the Firestore emulator image.
const envFirestoreImage = "GCP_LOCAL_FIRESTORE_IMAGE"

// envBigQueryImage replaces the BigQuery emulator image.
const envBigQueryImage = "GCP_LOCAL_BIGQUERY_IMAGE"

// envSpannerImage replaces the Spanner emulator image.
const envSpannerImage = "GCP_LOCAL_SPANNER_IMAGE"

// envBigtableImage and envDatastoreImage replace the Bigtable and Datastore
// emulator images.
const (
	envBigtableImage  = "GCP_LOCAL_BIGTABLE_IMAGE"
	envDatastoreImage = "GCP_LOCAL_DATASTORE_IMAGE"
	// envDatabaseImage replaces the image the Realtime Database emulator's
	// jar runs in.
	envDatabaseImage = "GCP_LOCAL_DATABASE_IMAGE"
	// envAuthImage replaces the Node.js image firebase-tools is installed
	// and the Auth emulator runs in.
	envAuthImage = "GCP_LOCAL_AUTH_IMAGE"
)

// containerEnv tells function containers where gcp-local's services are:
// the same variables as on the host, through host.docker.internal.
func containerEnv(cfg *gcplocal.Config) map[string]string {
	env := map[string]string{}
	for name, sc := range cfg.Services {
		if variable, value, ok := gcplocal.EmulatorHost(name, "http://host.docker.internal:"+strconv.Itoa(sc.Port)); ok && sc.Enabled {
			env[variable] = value
		}
	}
	return env
}
