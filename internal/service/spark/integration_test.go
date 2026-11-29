//go:build libvirt

package spark_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/ahmedmohamedut/kumo/internal/hypervisor"
	kumolibvirt "github.com/ahmedmohamedut/kumo/internal/hypervisor/libvirt"
	"github.com/ahmedmohamedut/kumo/internal/imagefetch"
	"github.com/ahmedmohamedut/kumo/internal/objectstore"
	"github.com/ahmedmohamedut/kumo/internal/objectstore/rustfs"
	"github.com/ahmedmohamedut/kumo/internal/service/capacity"
	"github.com/ahmedmohamedut/kumo/internal/service/image"
	"github.com/ahmedmohamedut/kumo/internal/service/instance"
	"github.com/ahmedmohamedut/kumo/internal/service/instancetype"
	"github.com/ahmedmohamedut/kumo/internal/service/keypair"
	"github.com/ahmedmohamedut/kumo/internal/service/spark"
	"github.com/ahmedmohamedut/kumo/internal/service/sparkcloudinit"
	"github.com/ahmedmohamedut/kumo/internal/service/subnet"
	"github.com/ahmedmohamedut/kumo/internal/service/system"
	"github.com/ahmedmohamedut/kumo/internal/service/task"
	"github.com/ahmedmohamedut/kumo/internal/service/vpc"
	"github.com/ahmedmohamedut/kumo/internal/store"
	"github.com/ahmedmohamedut/kumo/internal/store/sqlc"
	"github.com/ahmedmohamedut/kumo/internal/store/storetest"
	"github.com/ahmedmohamedut/kumo/internal/worker"
	"github.com/ahmedmohamedut/kumo/internal/worker/locks"
)

const (
	journeyCluster = "it-spark"
	// inputRows is the CSV the ETL job reads: n = 1..inputRows. The job
	// writes n*2, so the sum it reads back is inputRows*(inputRows+1).
	inputRows = 10000
	// longTotal is the long job's cached sum: 2 * (1 + ... + 200000).
	longTotal = "40000200000"
)

// TestSparkJourney is the M9.8 acceptance run on real hardware: a Spark
// cluster created through the real services on a real libvirtd and a real
// RustFS, from the M9.1 image, and used the way a user uses one
// (docs/design/09-spark.md).
//
// What only a real node can prove:
//
//   - the create task brings up a master and workers that register with it
//     under the cluster's secret, and the endpoint resolves in the VPC;
//   - from an instance in the VPC, with the client configuration as an admin
//     downloads it, a PySpark job reads from and writes to the cluster's
//     bucket through s3a with the cluster's own access key;
//   - the history server on the master lists the jobs from the event logs in
//     the bucket;
//   - a job running across a scale 2 -> 3 -> 1 gets an executor on the new
//     worker and finishes with the right answer after the decommission of two;
//   - a delete takes every VM, volume, the DNS record, the access key and the
//     secrets, and keeps the bucket and the event logs in it;
//   - no secret reaches kumod's log.
//
// The client is an ordinary instance of the VPC booted from the same image,
// imported a second time as a user image: an instance with a Spark client is
// what a user submits from. It reports through its serial console.
//
//	KUMO_TEST_SPARK_IMAGE=/path/to/kumo-spark-4.3-<date>.qcow2[.gz] \
//	KUMO_TEST_S3_ENDPOINT=http://127.0.0.1:9000 KUMO_TEST_S3_ACCESS_KEY=... KUMO_TEST_S3_SECRET_KEY=... \
//	make test-spark-journey
//
// The guests reach RustFS at the VPC's gateway on the endpoint's port unless
// KUMO_TEST_SPARK_S3_ENDPOINT says otherwise, so RustFS must listen there. It
// takes about 20 minutes and 18 GiB of memory at its peak (master, three
// workers and the client).
func TestSparkJourney(t *testing.T) {
	imagePath := os.Getenv("KUMO_TEST_SPARK_IMAGE")
	if imagePath == "" {
		t.Skip("set KUMO_TEST_SPARK_IMAGE to the image from packaging/images/spark-4.3 to run this")
	}
	if _, err := os.Stat(imagePath); err != nil {
		t.Fatalf("KUMO_TEST_SPARK_IMAGE: %v", err)
	}
	if os.Getenv("KUMO_TEST_S3_ENDPOINT") == "" {
		t.Skip("set KUMO_TEST_S3_ENDPOINT, KUMO_TEST_S3_ACCESS_KEY and KUMO_TEST_S3_SECRET_KEY to a RustFS to run this")
	}

	h := newSparkNode(t)
	bucket := h.makeBucket(t)
	engineImage := h.importImage(t, imagePath, "kumo-it-spark-4.3", image.KindEngine)
	clientImage := h.importImage(t, imagePath, "kumo-it-spark-client", image.KindUser)
	t.Logf("engine image %s, client image %s, bucket %s", engineImage, clientImage, bucket)

	keysBefore := h.accessKeys(t)
	created, err := h.clusters.Create(t.Context(), spark.CreateInput{
		Name:           journeyCluster,
		MasterType:     "kumo.medium",
		WorkerType:     "kumo.medium",
		WorkerCount:    2,
		ObjectStorage:  true,
		Buckets:        []string{bucket},
		EventLogBucket: bucket,
	})
	if err != nil {
		t.Fatalf("Create(): %v", err)
	}
	t.Logf("creating %s", created.ID)
	t.Cleanup(func() { h.deleteCluster(t, created.ID) })

	start := time.Now()
	ready := h.awaitCluster(t, created.ID, 20*time.Minute, func(c spark.Cluster) bool {
		return c.State == spark.StateActive && len(c.Nodes) == 3 && allAlive(c)
	})
	t.Logf("active with both workers registered after %s", time.Since(start).Round(time.Second))
	if ready.Endpoint == nil || ready.HistoryURL == nil {
		t.Fatalf("the cluster is active with endpoint %v and history %v", ready.Endpoint, ready.HistoryURL)
	}
	masterIP := ""
	for _, n := range ready.Nodes {
		if n.Role == spark.RoleMaster {
			masterIP = n.PrivateIP
		}
	}
	endpointHost := strings.TrimSuffix(strings.TrimPrefix(*ready.Endpoint, "spark://"), ":7077")

	t.Run("the endpoint resolves in the VPC to the master", func(t *testing.T) {
		if want := journeyCluster + "." + h.vpcName; endpointHost != want {
			t.Errorf("endpoint host = %q, want %q", endpointHost, want)
		}
		if got := h.resolveInVPC(t, endpointHost); got != masterIP {
			t.Errorf("%s resolves to %q, want the master's %q", endpointHost, got, masterIP)
		}
	})

	row, err := h.store.GetSparkCluster(t.Context(), sqlc.GetSparkClusterParams{ID: created.ID})
	if err != nil || !row.AccessKeyID.Valid {
		t.Fatalf("the cluster's row has no access key (%v)", err)
	}
	accessKey := row.AccessKeyID.String
	t.Run("the cluster has an access key of its own", func(t *testing.T) {
		if keysBefore[accessKey] {
			t.Errorf("access key %s existed before the cluster", accessKey)
		}
		if !h.accessKeys(t)[accessKey] {
			t.Errorf("RustFS has no access key %s", accessKey)
		}
	})
	secrets := h.readSecrets(t, created.ID)

	conf, err := h.clusters.ClientConfig(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("ClientConfig(): %v", err)
	}
	h.putObject(t, bucket, "input/numbers.csv", inputCSV())
	client := h.launchClient(t, clientImage, endpointHost, bucket, conf.Value())

	t.Run("a PySpark job from the VPC reads and writes the bucket", func(t *testing.T) {
		got := h.awaitMarker(t, client, "KUMO-CLIENT-ETL", 15*time.Minute)
		if want := fmt.Sprintf("%d:%d", inputRows, inputRows*(inputRows+1)); got != want {
			t.Errorf("the ETL job read back %s, want %s", got, want)
		}
		if got := h.marker(t, client, "KUMO-CLIENT-RESOLVED"); got != masterIP {
			t.Errorf("the client resolved the endpoint to %q, want %q", got, masterIP)
		}
		keys := h.listKeys(t, bucket, "output/etl/")
		if !hasKey(keys, "output/etl/_SUCCESS") || !hasSuffix(keys, ".parquet") {
			t.Errorf("the job's output in the bucket: %v", keys)
		}
	})

	t.Run("the history server lists the job", func(t *testing.T) {
		h.awaitHistory(t, masterIP, "kumo-it-etl")
	})

	want := h.awaitMarker(t, client, "KUMO-CLIENT-LONG-STARTED", 10*time.Minute)
	if want != longTotal {
		t.Fatalf("the long job cached a sum of %s, want %s", want, longTotal)
	}

	t.Run("scale 2 to 3 with a job running", func(t *testing.T) {
		h.scaleTo(t, ready, 3)
		got := h.awaitCluster(t, created.ID, 15*time.Minute, func(c spark.Cluster) bool {
			return c.State == spark.StateActive && len(c.Nodes) == 4 && allAlive(c)
		})
		if names := strings.Join(journeyWorkers(got), " "); names != "it-spark-default-1 it-spark-default-2 it-spark-default-3" {
			t.Errorf("workers = %s", names)
		}
	})

	// Give the running job a few rounds on the new worker's executor.
	time.Sleep(45 * time.Second)

	t.Run("scale 3 to 1 decommissions the newest with the job running", func(t *testing.T) {
		before := h.get(t, created.ID)
		gone := map[string]string{}
		for _, n := range before.Nodes {
			if n.Name == "it-spark-default-2" || n.Name == "it-spark-default-3" {
				gone[n.Name] = n.InstanceID
			}
		}
		h.scaleTo(t, before, 1)
		got := h.awaitCluster(t, created.ID, 30*time.Minute, func(c spark.Cluster) bool {
			return (c.State == spark.StateActive || c.State == spark.StateDegraded) && len(c.Nodes) == 2
		})
		if got.State != spark.StateActive {
			t.Errorf("after the scale-down the cluster is %s (%s): a worker was forced off", got.State, reason(got))
		}
		if names := strings.Join(journeyWorkers(got), " "); names != "it-spark-default-1" {
			t.Errorf("workers = %s, want it-spark-default-1", names)
		}
		for name, id := range gone {
			h.assertVMGone(t, name, id)
		}
	})

	t.Run("the job survives the scale-down", func(t *testing.T) {
		h.putObject(t, bucket, "control/scaled", []byte("done\n"))
		got := h.awaitMarker(t, client, "KUMO-CLIENT-LONG", 10*time.Minute)
		if got != longTotal {
			t.Errorf("after the scale-down the job's sum is %s, want %s", got, longTotal)
		}
		if wrong := h.marker(t, client, "KUMO-CLIENT-LONG-WRONG"); wrong != "" {
			t.Errorf("a round during the scale computed %s, want %s", wrong, longTotal)
		}
		if most, _ := strconv.Atoi(h.marker(t, client, "KUMO-CLIENT-LONG-EXECUTORS")); most < 3 {
			t.Errorf("the job had at most %d executors: the scale-up's worker never served it", most)
		}
		t.Logf("the job ran %s rounds across the scale", h.marker(t, client, "KUMO-CLIENT-LONG-ROUNDS"))
		h.awaitMarker(t, client, "KUMO-CLIENT-DONE", 5*time.Minute)
		if !hasKey(h.listKeys(t, bucket, "output/long/"), "output/long/_SUCCESS") {
			t.Error("the long job wrote no result to the bucket")
		}
		h.awaitHistory(t, masterIP, "kumo-it-long")
	})

	t.Run("no secret is in the log", func(t *testing.T) {
		logged := h.logs()
		for name, value := range secrets {
			if strings.Contains(logged, value) {
				t.Errorf("the log carries the cluster's %s", name)
			}
		}
	})

	t.Run("a delete takes VMs, volumes, the name, the key and the secrets and keeps the bucket", func(t *testing.T) {
		last := h.get(t, created.ID)
		h.deleteCluster(t, created.ID)
		for _, n := range last.Nodes {
			h.assertVMGone(t, n.Name, n.InstanceID)
		}
		if _, err := os.Stat(filepath.Join(h.dataDir, "spark", created.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the secrets directory survived the delete (stat: %v)", err)
		}
		// dnsmasq rereads its hosts file on the signal libvirt sends after the
		// update, so the name may answer for a moment after the delete; a
		// DHCP lease renamed after the record would answer until it expired.
		gone := time.Now()
		for {
			addr, err := h.lookupInVPC(endpointHost)
			if err != nil {
				t.Logf("%s stopped resolving %s after the delete", endpointHost, time.Since(gone).Round(100*time.Millisecond))
				break
			}
			if time.Since(gone) > time.Minute {
				t.Errorf("%s still resolves to %v a minute after the delete", endpointHost, addr)
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
		if h.accessKeys(t)[accessKey] {
			t.Errorf("access key %s survived the delete", accessKey)
		}
		if _, err := h.objects.HeadBucket(t.Context(), bucket); err != nil {
			t.Errorf("the bucket did not survive the delete: %v", err)
		}
		logs := 0
		for _, k := range h.listKeys(t, bucket, "spark-events/"+created.ID+"/") {
			if !strings.HasSuffix(k, "/.keep") {
				logs++
			}
		}
		if logs == 0 {
			t.Error("no event log is left in the bucket after the delete")
		}
		if !hasKey(h.listKeys(t, bucket, "output/etl/"), "output/etl/_SUCCESS") {
			t.Error("the job's output did not survive the delete")
		}
	})

	t.Run("no secret is in the log after the delete", func(t *testing.T) {
		logged := h.logs()
		for name, value := range secrets {
			if strings.Contains(logged, value) {
				t.Errorf("the log carries the cluster's %s", name)
			}
		}
	})
}

// sparkNode is the control plane of the journey: the real services over a
// real libvirtd and a real RustFS, wired the way internal/cli/serve.go wires
// them.
type sparkNode struct {
	store         *store.Store
	hv            *kumolibvirt.Client
	objects       *rustfs.Store
	images        *image.Service
	instances     *instance.Service
	clusters      *spark.Service
	instancesPool string
	vpcName       string
	gateway       string
	dataDir       string
	logBuffer     *lockedBuffer
}

func newSparkNode(t *testing.T) *sparkNode {
	t.Helper()

	socket := os.Getenv("KUMO_TEST_LIBVIRT_SOCKET")
	if socket == "" {
		socket = "/var/run/libvirt/libvirt-sock"
	}
	logBuffer := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logBuffer, &slog.HandlerOptions{Level: slog.LevelDebug}))

	hv, err := kumolibvirt.New(logger, "unix://"+socket)
	if err != nil {
		t.Skipf("no libvirt at %s: %v", socket, err)
	}
	if err := hv.Ping(t.Context()); err != nil {
		t.Skipf("libvirt at %s does not answer: %v", socket, err)
	}
	t.Cleanup(func() { _ = hv.Close() })

	s3Endpoint := os.Getenv("KUMO_TEST_S3_ENDPOINT")
	objects, err := rustfs.New(rustfs.Options{
		Endpoint:  s3Endpoint,
		AccessKey: os.Getenv("KUMO_TEST_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("KUMO_TEST_S3_SECRET_KEY"),
	})
	if err != nil {
		t.Fatalf("rustfs.New(): %v", err)
	}
	if err := objects.Ping(t.Context()); err != nil {
		t.Fatalf("RustFS at %s does not answer: %v", s3Endpoint, err)
	}

	// The pools hold a 3 GiB image twice and five root disks: not a tmpfs.
	dataDir := os.Getenv("KUMO_TEST_DATA_DIR")
	if dataDir == "" {
		dataDir = t.TempDir()
	} else {
		dataDir = filepath.Join(dataDir, "kumo-it-spark")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dataDir, err)
		}
	}
	if err := os.Chmod(dataDir, 0o755); err != nil {
		t.Fatalf("Chmod(%s): %v", dataDir, err)
	}
	consoleDir := filepath.Join(dataDir, "console")
	if err := os.MkdirAll(consoleDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", consoleDir, err)
	}
	labelForVirtlogd(t, consoleDir)

	const (
		imagesPool    = "kumo-it-spark-images"
		instancesPool = "kumo-it-spark-instances"
		network       = "kumo-it-spark-net"
	)
	if err := hv.EnsureInfra(t.Context(), hypervisor.InfraConfig{
		ImagesPool: imagesPool, InstancesPool: instancesPool, Network: network, DataDir: dataDir,
	}); err != nil {
		t.Fatalf("EnsureInfra(): %v", err)
	}

	db := storetest.New(t)
	subnetLocks := locks.New()
	tasks, err := task.New(task.Options{Store: db})
	if err != nil {
		t.Fatalf("task.New(): %v", err)
	}
	subnets, err := subnet.New(subnet.Options{Logger: logger, Store: db, Locks: subnetLocks})
	if err != nil {
		t.Fatalf("subnet.New(): %v", err)
	}
	vpcCIDR := os.Getenv("KUMO_TEST_VPC_CIDR")
	if vpcCIDR == "" {
		vpcCIDR = "10.179.0.0/24"
	}
	vpcs, err := vpc.New(vpc.Options{
		Logger: logger, Store: db, Hypervisor: hv, Tasks: tasks, Subnets: subnets, DefaultVPCCIDR: vpcCIDR,
	})
	if err != nil {
		t.Fatalf("vpc.New(): %v", err)
	}
	types, err := instancetype.New(instancetype.Options{Logger: logger, Store: db})
	if err != nil {
		t.Fatalf("instancetype.New(): %v", err)
	}
	pairs, err := keypair.New(keypair.Options{Logger: logger, Store: db})
	if err != nil {
		t.Fatalf("keypair.New(): %v", err)
	}
	staging := filepath.Join(dataDir, "staging")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", staging, err)
	}
	images, err := image.New(image.Options{
		Logger: logger, Store: db, Hypervisor: hv, Tasks: tasks,
		Downloader: imagefetch.New(imagefetch.Options{MaxBytes: 16 << 30, AllowPrivateNetworks: true}),
		ImagesPool: imagesPool, TempDir: staging, MaxBytes: 16 << 30,
	})
	if err != nil {
		t.Fatalf("image.New(): %v", err)
	}

	limits := capacity.Limits{MemoryReserveMiB: 1024, VCPUOvercommit: 4}
	sys := system.New(logger, "test", "libvirt", db, hv, db)
	sys.SetLimits(limits)

	defaultVPC, err := vpcs.Bootstrap(t.Context(), network)
	if err != nil {
		t.Fatalf("vpc.Bootstrap(): %v", err)
	}
	t.Logf("VPC %s (%s) on %s", defaultVPC.ID, defaultVPC.Name, defaultVPC.CIDR)
	vpcRow, err := vpcs.Get(t.Context(), defaultVPC.ID)
	if err != nil {
		t.Fatalf("Get(VPC): %v", err)
	}

	// The guests reach RustFS where any VPC guest reaches the host: its
	// gateway address, on the port kumod uses.
	guestS3 := os.Getenv("KUMO_TEST_SPARK_S3_ENDPOINT")
	if guestS3 == "" {
		u, err := url.Parse(s3Endpoint)
		if err != nil {
			t.Fatalf("KUMO_TEST_S3_ENDPOINT: %v", err)
		}
		port := u.Port()
		if port == "" {
			port = "80"
			if u.Scheme == "https" {
				port = "443"
			}
		}
		guestS3 = u.Scheme + "://" + net.JoinHostPort(vpcRow.GatewayIP, port)
	}
	t.Logf("the guests reach S3 at %s", guestS3)

	instances, err := instance.New(instance.Options{
		Logger: logger, Store: db, Hypervisor: hv, Volumes: hv, Tasks: tasks,
		Images: images, Types: types, KeyPairs: pairs, Capacity: sys,
		InstancesPool: instancesPool, ImagesPool: imagesPool,
		ConsoleDir: consoleDir,
		Network:    defaultVPC.LibvirtNetwork, SubnetLocks: subnetLocks, Limits: limits,
		PollInterval: 2 * time.Second, PollTimeout: 3 * time.Minute, StopTimeout: 2 * time.Minute,
	})
	if err != nil {
		t.Fatalf("instance.New(): %v", err)
	}
	clusters, err := spark.New(spark.Options{
		Logger: logger, Store: db, Hypervisor: hv, Instances: instances, Tasks: tasks,
		ObjectStore: objects, S3Endpoint: guestS3,
		DataDir: dataDir, API: spark.RealAPI,
		ReadyTimeout: 15 * time.Minute, ProbeInterval: 10 * time.Second, PollInterval: 5 * time.Second,
		DrainTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("spark.New(): %v", err)
	}

	out := &sparkNode{
		store: db, hv: hv, objects: objects, images: images, instances: instances, clusters: clusters,
		instancesPool: instancesPool, vpcName: defaultVPC.Name,
		gateway: vpcRow.GatewayIP, dataDir: dataDir, logBuffer: logBuffer,
	}

	// The workers and the reconciler run under a context of their own: Go
	// cancels t.Context() before the cleanups, which queue deletes.
	runCtx, stopRun := context.WithCancel(context.Background())
	registry := worker.Registry{}
	for _, r := range []worker.Registry{images.Handler(), instances.Handler(), vpcs.Handler(), clusters.Handler()} {
		for k, v := range r {
			registry[k] = v
		}
	}
	pool := worker.New(worker.Options{
		Logger: logger, Store: db, Workers: 3, PollInterval: 200 * time.Millisecond, Registry: registry,
	})
	if err := pool.Start(runCtx); err != nil {
		stopRun()
		t.Fatalf("worker.Start(): %v", err)
	}
	reconciler, err := worker.NewReconciler(worker.ReconcilerOptions{
		Logger: logger, Interval: 5 * time.Second,
		Pass: func(ctx context.Context) error {
			if _, err := instances.Reconcile(ctx); err != nil {
				return err
			}
			_, err := clusters.Reconcile(ctx)
			return err
		},
		Hint: instances.ReconcileInstance,
	})
	if err != nil {
		t.Fatalf("worker.NewReconciler(): %v", err)
	}
	if err := reconciler.Start(runCtx); err != nil {
		stopRun()
		t.Fatalf("reconciler.Start(): %v", err)
	}

	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if row, err := db.GetDefaultSubnet(ctx); err == nil {
			if err := subnets.Delete(ctx, row.ID); err != nil {
				t.Logf("delete the default subnet: %v", err)
			}
		}
		if _, err := vpcs.Delete(ctx, defaultVPC.ID); err != nil {
			t.Logf("delete the VPC: %v", err)
		} else {
			deadline := time.Now().Add(2 * time.Minute)
			for time.Now().Before(deadline) {
				if _, err := vpcs.Get(ctx, defaultVPC.ID); err != nil {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
		}
		stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_ = reconciler.Stop(stopCtx)
		_ = pool.Stop(stopCtx)
		stopRun()
	})
	return out
}

// labelForVirtlogd gives the console directory the SELinux type virtlogd may
// write, on a host that enforces SELinux (as the Kubernetes journey does).
func labelForVirtlogd(t *testing.T, dir string) {
	t.Helper()
	enforce, err := os.ReadFile("/sys/fs/selinux/enforce")
	if err != nil || strings.TrimSpace(string(enforce)) != "1" {
		return
	}
	if out, err := exec.CommandContext(t.Context(), "chcon", "-t", "virt_log_t", dir).CombinedOutput(); err != nil {
		t.Fatalf("SELinux is enforcing and %s cannot be labeled virt_log_t: %v: %s", dir, err, out)
	}
}

// makeBucket is the user's bucket, made before the cluster and removed only
// by the test's cleanup: the cluster's delete must leave it.
func (h *sparkNode) makeBucket(t *testing.T) string {
	t.Helper()
	name := "kumo-it-spark-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := h.objects.CreateBucket(t.Context(), name); err != nil {
		t.Fatalf("CreateBucket(%s): %v", name, err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if _, err := h.objects.EmptyBucket(ctx, name); err != nil {
			t.Logf("empty the bucket: %v", err)
		}
		if err := h.objects.DeleteBucket(ctx, name); err != nil {
			t.Logf("delete the bucket: %v", err)
		}
	})
	return name
}

func (h *sparkNode) putObject(t *testing.T, bucket, key string, body []byte) {
	t.Helper()
	if err := h.objects.PutObject(t.Context(), bucket, key, bytes.NewReader(body), int64(len(body)), "text/plain"); err != nil {
		t.Fatalf("PutObject(%s/%s): %v", bucket, key, err)
	}
}

func (h *sparkNode) listKeys(t *testing.T, bucket, prefix string) []string {
	t.Helper()
	var keys []string
	cursor := ""
	for {
		page, err := h.objects.ListObjects(t.Context(), bucket, objectstore.ListInput{Prefix: prefix, Cursor: cursor})
		if err != nil {
			t.Fatalf("ListObjects(%s/%s): %v", bucket, prefix, err)
		}
		for _, o := range page.Objects {
			keys = append(keys, o.Key)
		}
		if page.NextCursor == "" {
			return keys
		}
		cursor = page.NextCursor
	}
}

func (h *sparkNode) accessKeys(t *testing.T) map[string]bool {
	t.Helper()
	keys, err := h.objects.ListAccessKeys(t.Context())
	if err != nil {
		t.Fatalf("ListAccessKeys(): %v", err)
	}
	out := map[string]bool{}
	for _, k := range keys {
		out[k] = true
	}
	return out
}

// readSecrets reads the cluster's secrets from where Kumo keeps them, so the
// log can be searched for them.
func (h *sparkNode) readSecrets(t *testing.T, clusterID string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, name := range []string{"spark.secret", "s3.secret"} {
		raw, err := os.ReadFile(filepath.Join(h.dataDir, "spark", clusterID, name))
		if err != nil {
			t.Fatalf("read the cluster's %s: %v", name, err)
		}
		value := strings.TrimSpace(string(raw))
		if len(value) < 16 {
			t.Fatalf("the cluster's %s is %d bytes", name, len(value))
		}
		out[name] = value
	}
	return out
}

// importImage serves the image over loopback and imports it as an operator
// would. A .gz goes through the gzip transport.
func (h *sparkNode) importImage(t *testing.T, path, name string, kind image.Kind) string {
	t.Helper()

	server := serveFile(t, path)
	in := image.ImportInput{
		Name:         name,
		SourceURL:    server + "/" + filepath.Base(path),
		OSFamily:     "linux",
		Architecture: "x86_64",
		DefaultUser:  "ubuntu",
		MinDiskGB:    8,
		Kind:         kind,
	}
	if kind == image.KindEngine {
		in.Engine, in.EngineVersion = image.EngineSpark, "4.3"
	}
	imported, err := h.images.Import(t.Context(), in)
	if err != nil {
		t.Fatalf("Import(%s): %v", name, err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if _, err := h.images.Delete(ctx, imported.ID); err != nil {
			t.Logf("delete the image %s: %v", name, err)
			return
		}
		deadline := time.Now().Add(2 * time.Minute)
		for time.Now().Before(deadline) {
			if _, err := h.images.Get(ctx, imported.ID); err != nil {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	})

	deadline := time.Now().Add(15 * time.Minute)
	for {
		got, err := h.images.Get(t.Context(), imported.ID)
		if err != nil {
			t.Fatalf("Get(%q): %v", imported.ID, err)
		}
		switch got.State {
		case image.StateAvailable:
			return got.ID
		case image.StateFailed:
			t.Fatalf("the import of %s failed: %v", name, got.StateReason)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the image %s is %s after 15 minutes", name, got.State)
		}
		time.Sleep(time.Second)
	}
}

func serveFile(t *testing.T, path string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen(): %v", err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			file, err := os.Open(path) //nolint:gosec // the path the test was given
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			defer file.Close() //nolint:errcheck // a read-only handle
			info, err := file.Stat()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Method == http.MethodHead {
				return
			}
			_, _ = io.Copy(w, file)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
	return "http://" + listener.Addr().String()
}

func inputCSV() []byte {
	var b strings.Builder
	b.WriteString("n\n")
	for i := 1; i <= inputRows; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	return []byte(b.String())
}

// launchClient boots the VPC instance the jobs are submitted from, with the
// client configuration as an admin downloads it.
func (h *sparkNode) launchClient(t *testing.T, imageID, endpointHost, bucket, clientConf string) string {
	t.Helper()
	launched, err := h.instances.Launch(t.Context(), instance.LaunchInput{
		Name: "it-spark-client", ImageID: imageID, InstanceType: "kumo.small", Count: 1,
		UserData: clientSeed(t, endpointHost, bucket, clientConf),
	})
	if err != nil {
		t.Fatalf("Launch(client): %v", err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		if t.Failed() {
			if out, err := h.instances.ConsoleOutput(ctx, launched.ID, 64); err == nil {
				t.Logf("--- client console (tail)\n%s", out.Output)
			}
		}
		if _, err := h.instances.Terminate(ctx, launched.ID); err != nil {
			t.Logf("terminate the client: %v", err)
			return
		}
		deadline := time.Now().Add(3 * time.Minute)
		for time.Now().Before(deadline) {
			if _, err := h.instances.Get(ctx, launched.ID, false); err != nil {
				return
			}
			time.Sleep(time.Second)
		}
	})
	return launched.ID
}

// clientSeed is the client's cloud-config: the downloaded configuration as it
// is, two PySpark jobs, and a script that runs them the way the console's
// example says and reports on the serial console.
func clientSeed(t *testing.T, endpointHost, bucket, clientConf string) string {
	t.Helper()
	script := `#!/usr/bin/env bash
set -uo pipefail
export LC_ALL=C SPARK_HOME=/opt/spark
say() { printf '%s\n' "$*" >/dev/console; }
fail() { say "client: $*"; tail -n 60 /root/*.log >/dev/console 2>&1; say "KUMO-CLIENT-FAILED"; exit 1; }
addr=""
for _ in $(seq 1 100); do
  addr=$(getent hosts ` + endpointHost + ` | awk '{print $1; exit}')
  [ -n "$addr" ] && break
  sleep 3
done
[ -n "$addr" ] || fail "` + endpointHost + ` does not resolve"
say "KUMO-CLIENT-RESOLVED=$addr"
me=$(hostname -I | cut -d' ' -f1)
submit() { /opt/spark/bin/spark-submit --properties-file /root/kumo.conf --conf "spark.driver.host=$me" "$@"; }
submit /root/etl.py >/root/etl.log 2>&1 || fail "the ETL job exited $?"
submit /root/long.py >/root/long.log 2>&1 || fail "the long job exited $?"
say "KUMO-CLIENT-DONE"
`
	prelude := `import time
from pyspark import StorageLevel
from pyspark.sql import SparkSession, functions as F

con = open("/dev/console", "w")
def say(s):
    con.write(s + "\n")
    con.flush()

B = "` + bucket + `"
`
	etl := prelude + `spark = SparkSession.builder.appName("kumo-it-etl").getOrCreate()
df = spark.read.csv("s3a://%s/input/numbers.csv" % B, header=True, inferSchema=True)
df.withColumn("double", F.col("n") * 2).write.mode("overwrite").parquet("s3a://%s/output/etl" % B)
row = spark.read.parquet("s3a://%s/output/etl" % B).agg(F.count("*").alias("c"), F.sum("double").alias("s")).collect()[0]
say("KUMO-CLIENT-ETL=%d:%d" % (row["c"], row["s"]))
spark.stop()
`
	// The long job keeps computing over cached data until the test writes
	// the control object, which it does after the scale-down, so the scale
	// happens under a running job by construction.
	long := prelude + `spark = SparkSession.builder.appName("kumo-it-long").getOrCreate()
sc = spark.sparkContext
control = sc._jvm.org.apache.hadoop.fs.Path("s3a://%s/control/scaled" % B)
fs = control.getFileSystem(sc._jsc.hadoopConfiguration())
def executors():
    return sc._jsc.sc().getExecutorMemoryStatus().size() - 1
rdd = sc.parallelize(range(1, 200001), 24).map(lambda x: x * 2).persist(StorageLevel.MEMORY_ONLY)
want = rdd.sum()
say("KUMO-CLIENT-LONG-STARTED=%d" % want)
most, rounds = executors(), 0
deadline = time.time() + 3000
while time.time() < deadline and not fs.exists(control):
    got = rdd.map(lambda x: x + 1).sum() - rdd.count()
    if got != want:
        say("KUMO-CLIENT-LONG-WRONG=%d" % got)
    rounds += 1
    most = max(most, executors())
    time.sleep(2)
final = rdd.sum()
say("KUMO-CLIENT-LONG-EXECUTORS=%d" % most)
say("KUMO-CLIENT-LONG-ROUNDS=%d" % rounds)
spark.createDataFrame([(final, most, rounds)], "sum long, executors int, rounds int").write.mode("overwrite").json("s3a://%s/output/long" % B)
say("KUMO-CLIENT-LONG=%d" % final)
spark.stop()
`
	doc := map[string]any{
		"ssh_pwauth": false,
		"write_files": []map[string]string{
			{"path": "/root/kumo.conf", "permissions": "0600", "content": clientConf},
			{"path": "/root/etl.py", "permissions": "0600", "content": etl},
			{"path": "/root/long.py", "permissions": "0600", "content": long},
			{"path": "/run/kumo-client.sh", "permissions": "0700", "content": script},
		},
		"runcmd": [][]string{{"bash", "/run/kumo-client.sh"}},
	}
	body, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	out := "#cloud-config\n" + string(body)
	if len(out) > instance.MaxUserDataBytes {
		t.Fatalf("the client's seed is %d bytes, over the %d an instance takes", len(out), instance.MaxUserDataBytes)
	}
	return out
}

// marker is the last value the client printed a KUMO-CLIENT-* marker with,
// "" if none; it fails the test on a client that reported a failure.
func (h *sparkNode) marker(t *testing.T, instanceID, name string) string {
	t.Helper()
	out, err := h.instances.ConsoleOutput(t.Context(), instanceID, instance.MaxConsoleTailKiB)
	if err != nil {
		return ""
	}
	if strings.Contains(out.Output, "KUMO-CLIENT-FAILED") {
		t.Fatalf("the client reported a failure:\n%s", tailLines(out.Output, 80))
	}
	value := ""
	for _, line := range strings.Split(out.Output, "\n") {
		if i := strings.Index(line, name+"="); i >= 0 {
			if f := strings.Fields(line[i+len(name)+1:]); len(f) > 0 {
				value = f[0]
			}
		} else if strings.TrimSpace(line) == name || strings.HasSuffix(strings.TrimSpace(line), " "+name) {
			value = "printed"
		}
	}
	return value
}

func (h *sparkNode) awaitMarker(t *testing.T, instanceID, name string, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if v := h.marker(t, instanceID, name); v != "" {
			return v
		}
		if time.Now().After(deadline) {
			out, _ := h.instances.ConsoleOutput(t.Context(), instanceID, 64)
			t.Fatalf("the client never printed %s in %s; console tail:\n%s", name, timeout, tailLines(out.Output, 60))
		}
		time.Sleep(3 * time.Second)
	}
}

// awaitHistory waits until the history server on the master lists a
// completed application of the name, read as a VPC host reads it.
func (h *sparkNode) awaitHistory(t *testing.T, masterIP, app string) {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	target := "http://" + net.JoinHostPort(masterIP, strconv.Itoa(sparkcloudinit.HistoryPort)) + "/api/v1/applications"
	deadline := time.Now().Add(3 * time.Minute)
	var last string
	for time.Now().Before(deadline) {
		resp, err := client.Get(target) //nolint:noctx // a test's bounded client
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			last = string(body)
			var apps []struct {
				Name     string `json:"name"`
				Attempts []struct {
					Completed bool `json:"completed"`
				} `json:"attempts"`
			}
			if json.Unmarshal(body, &apps) == nil {
				for _, a := range apps {
					if a.Name == app && len(a.Attempts) > 0 && a.Attempts[0].Completed {
						return
					}
				}
			}
		} else {
			last = err.Error()
		}
		time.Sleep(5 * time.Second)
	}
	t.Errorf("the history server never listed %s as completed; last answer: %s", app, last)
}

func (h *sparkNode) get(t *testing.T, id string) spark.Cluster {
	t.Helper()
	c, err := h.clusters.Get(t.Context(), id)
	if err != nil {
		t.Fatalf("Get(%q): %v", id, err)
	}
	return c
}

// awaitCluster waits for a cluster to satisfy done, failing early on failed.
func (h *sparkNode) awaitCluster(
	t *testing.T, id string, timeout time.Duration, done func(spark.Cluster) bool,
) spark.Cluster {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		c := h.get(t, id)
		if done(c) {
			return c
		}
		if c.State == spark.StateFailed {
			t.Logf("service log:\n%s", h.logTail(60))
			t.Fatalf("the cluster failed: %s", reason(c))
		}
		if time.Now().After(deadline) {
			t.Logf("service log:\n%s", h.logTail(60))
			t.Fatalf("after %s the cluster is %s (%s) with nodes %+v", timeout, c.State, reason(c), c.Nodes)
		}
		time.Sleep(3 * time.Second)
	}
}

func (h *sparkNode) scaleTo(t *testing.T, c spark.Cluster, desired int) {
	t.Helper()
	if _, err := h.clusters.Scale(t.Context(), c.ID, c.NodeGroups[0].ID, desired); err != nil {
		t.Fatalf("Scale(%d): %v", desired, err)
	}
	h.awaitCluster(t, c.ID, time.Minute, func(c spark.Cluster) bool {
		return c.NodeGroups[0].DesiredSize == desired
	})
}

func (h *sparkNode) vpcResolver() *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, net.JoinHostPort(h.gateway, "53"))
		},
	}
}

func (h *sparkNode) lookupInVPC(name string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return h.vpcResolver().LookupHost(ctx, name)
}

func (h *sparkNode) resolveInVPC(t *testing.T, name string) string {
	t.Helper()
	addrs, err := h.lookupInVPC(name)
	if err != nil || len(addrs) == 0 {
		t.Fatalf("%s does not resolve in the VPC: %v", name, err)
	}
	return addrs[0]
}

func (h *sparkNode) assertVMGone(t *testing.T, name, instanceID string) {
	t.Helper()
	if _, err := h.hv.GetDomain(t.Context(), instanceID); !errors.Is(err, hypervisor.ErrNotFound) {
		t.Errorf("%s's domain survived (err = %v)", name, err)
	}
	if _, err := h.store.GetInstance(t.Context(), sqlc.GetInstanceParams{ID: instanceID}); err == nil {
		t.Errorf("%s's instance row survived", name)
	}
	for _, volume := range []string{hypervisor.RootDiskName(instanceID), hypervisor.SeedISOName(instanceID)} {
		if _, err := h.hv.VolumePath(t.Context(), h.instancesPool, volume); !errors.Is(err, hypervisor.ErrNotFound) {
			t.Errorf("%s's volume %s survived (err = %v)", name, volume, err)
		}
	}
}

// deleteCluster deletes a cluster and waits for it to go, tolerating one that
// is already gone: it is a step of the test and its cleanup.
func (h *sparkNode) deleteCluster(t *testing.T, id string) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	c, err := h.clusters.Get(ctx, id)
	if err != nil {
		return
	}
	if c.State != spark.StateDeleting {
		if _, err := h.clusters.Delete(ctx, id); err != nil {
			t.Logf("delete the cluster: %v", err)
		}
	}
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := h.clusters.Get(ctx, id); err != nil {
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Errorf("the cluster was still there five minutes after the delete\nservice log:\n%s", h.logTail(40))
}

func (h *sparkNode) logs() string { return h.logBuffer.String() }

func (h *sparkNode) logTail(n int) string { return tailLines(h.logs(), n) }

func tailLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func allAlive(c spark.Cluster) bool {
	for _, n := range c.Nodes {
		if n.Alive == nil || !*n.Alive {
			return false
		}
	}
	return len(c.Nodes) > 0
}

func journeyWorkers(c spark.Cluster) []string {
	var names []string
	for _, n := range c.Nodes {
		if n.Role == spark.RoleWorker {
			names = append(names, n.Name)
		}
	}
	return names
}

func reason(c spark.Cluster) string {
	if c.StateReason == nil {
		return "no reason recorded"
	}
	return *c.StateReason
}

func hasKey(keys []string, want string) bool {
	for _, k := range keys {
		if k == want {
			return true
		}
	}
	return false
}

func hasSuffix(keys []string, suffix string) bool {
	for _, k := range keys {
		if strings.HasSuffix(k, suffix) {
			return true
		}
	}
	return false
}

// lockedBuffer is a slog destination the test reads while the workers write.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
