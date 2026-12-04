# Spark 4.2 with Delta Lake golden image

The recipe for the image every node of a Kumo Spark cluster boots from, master
and worker alike; the seed kumod renders decides which. Built **once, outside
Kumo**, published gzipped with its SHA256, and imported into a node with
`kind=engine`, `engine=spark`, `engine_version=4.2`. See
[`docs/design/09-spark.md`](../../../docs/design/09-spark.md) §7 for why it
works this way, and [`../README.md`](../README.md) for the build every recipe
shares and how images are published.

It is the [Spark 4.3 image](../spark-4.3/) with Delta Lake added, on Spark 4.2
because Delta's newest release (4.4.1) is built for Spark 4.2 and for no later
Spark: Delta reaches into Spark internals that change between minors, and is
published per Spark minor (`delta-spark_4.2_2.13`). When Delta ships a build for
Spark 4.3, Delta belongs in that image instead and this one can retire.

## What is in it

| Component | Version | From |
|---|---|---|
| Ubuntu | 26.04 LTS, one kernel, no headers, no snapd | `cloud-images.ubuntu.com/resolute` |
| OpenJDK | 21, headless | Ubuntu |
| Python | the release's `python3`, for PySpark | Ubuntu |
| Spark, with PySpark | 4.2.1 (`bin-hadoop3`, Hadoop 3.5.0), SHA-512 pinned | `archive.apache.org` |
| `hadoop-aws` | 3.5.0, SHA-512 pinned | Maven Central |
| AWS SDK v2 bundle | 2.35.4, SHA-512 pinned | Maven Central |
| `analyticsaccelerator-s3` | 1.3.1, SHA-512 pinned (a compile dependency of `hadoop-aws` 3.5.0) | Maven Central |
| Delta Lake | 4.4.1: `delta-spark_4.2_2.13` and `delta-storage`, SHA-512 pinned, and the Python API from the jar | Maven Central |

Spark is at `/opt/spark` (a link to `/opt/spark-4.2.1`) with the three S3 jars and
the two Delta jars in `jars/`, so neither `s3a://` nor Delta needs a download at
run time. Delta's Python module (`delta.tables`) is in the system Python's
site-packages. SparkR and the YARN and
Kubernetes extras are left out. Three systemd units are installed **disabled**
-- `spark-master`, `spark-worker` and `spark-history` -- and a node's seed
enables the ones for its role after writing `/etc/spark/spark-defaults.conf`
(the secret, encryption, the S3 settings) and `/etc/spark/kumo-node.env`.
Nothing in the image belongs to a cluster. `/etc/kumo-image` records the exact
versions a build contains.

Stopping `spark-worker` drains it: `/usr/lib/kumo/spark-worker-drain` asks
Spark to decommission the worker and waits until no executor or driver is left
on it, bounded by `SPARK_DRAIN_TIMEOUT` (09-spark.md S13). A graceful shutdown
of the VM is therefore a graceful scale-down.

## Using Delta

Delta is on every node's classpath but **not switched on**: the
`spark-defaults.conf` a node's seed writes is the same for every Spark image,
and Delta's catalog set on a node without Delta's jars would break every query.
A session enables it with two settings:

```sh
spark-submit \
  --conf spark.sql.extensions=io.delta.sql.DeltaSparkSessionExtension \
  --conf spark.sql.catalog.spark_catalog=org.apache.spark.sql.delta.catalog.DeltaCatalog \
  job.py
```

or the same two lines appended to the client `spark-defaults.conf` downloaded
from the console. A driver outside the cluster needs Delta 4.4.1 for Spark 4.2
itself (`--packages io.delta:delta-spark_4.2_2.13:4.4.1`, or
`pip install delta-spark==4.4.1` beside PySpark 4.2.1); the executors already
have it. Tables live on `s3a://` paths like any other data:
`df.write.format("delta").save("s3a://data/events")`.

Only the two jars are installed. The rest of what Maven resolves for
`delta-spark` are older copies of jars Spark ships (Jackson, Parquet, Hadoop
client, RoaringBitmap) and the Unity Catalog client, which a Kumo cluster does
not talk to.

## Build

```sh
./build.sh                      # writes out/kumo-spark-4.2-delta-<UTC date>.qcow2
./verify.sh --image out/kumo-spark-4.2-delta-<date>.qcow2
```

A version bump is an edit to the variables at the top of the provision script
in `build.cloud-config.yaml`: the version, the URL and the SHA-512 of each
download. `hadoop-aws` must be the Hadoop version Spark bundles
(`hadoop.version` in Spark's `spark-parent` POM), and the AWS SDK bundle the one
that Hadoop names (`aws-java-sdk-v2.version` in `hadoop-project`). Delta must be a release built
for this Spark minor (`delta-spark_4.2_2.13`), and only `delta-spark` and
`delta-storage` are fetched.

## Verify

`verify.sh` boots the image as a master, a worker and a history server in one
VM, with a seed configuring what a cluster's will (`verify.cloud-config.yaml`),
and checks in the guest:

- the master answers and the worker registers `ALIVE`;
- SparkPi and a PySpark job run with authentication and encryption on;
- a Delta table is written, MERGEd into, deleted from, read back at version 0
  and its history read, through the Python API, on the cluster;
- a client with the wrong secret is refused;
- nothing listens on the REST submission port (6066);
- the history server lists the jobs from their event logs;
- and, from outside, that booting left the image file unchanged.
