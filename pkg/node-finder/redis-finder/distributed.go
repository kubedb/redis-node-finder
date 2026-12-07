/*
Copyright AppsCode Inc. and Contributors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package redis_finder

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"kubedb.dev/apimachinery/apis/kubedb"
	v1 "kubedb.dev/apimachinery/apis/kubedb/v1"

	"k8s.io/klog/v2"
)

// A distributed (multi-cluster) Redis runs its pods on OCM managed spoke clusters.
// A spoke has no Redis object and no PetSet to read the topology from, and a pod IP
// is not reachable from the other clusters. So the operator passes the topology in
// env vars, and every node is addressed by the slice IP its per-pod KubeSlice
// ServiceExport publishes as <pod>.<governing service>.<ns>.svc.slice.local
// (DATABASE_GOVERNING_SERVICE already carries the slice suffix).
const (
	envDistributed     = "DISTRIBUTED"
	envClusterShards   = "CLUSTER_SHARDS"
	envClusterReplicas = "CLUSTER_REPLICAS"

	sliceLookupRetryInterval = 2 * time.Second
)

// IsDistributed reports whether this pod belongs to a distributed Redis.
func IsDistributed() bool {
	return os.Getenv(envDistributed) == "true"
}

func requiredIntEnv(key string) (int, error) {
	v, err := strconv.Atoi(os.Getenv(key))
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("env %s must be a positive integer, got %q", key, os.Getenv(key))
	}
	return v, nil
}

// resolver returns the address of a host. It is a variable so tests can fake DNS.
type resolver func(host string) (string, error)

func lookupFirstIP(host string) (string, error) {
	addrs, err := net.LookupHost(host)
	if err != nil {
		return "", err
	}
	if len(addrs) == 0 {
		return "", fmt.Errorf("no address for %s", host)
	}
	return addrs[0], nil
}

// waitForSliceIP blocks until host resolves, the way the non-distributed path waits
// for every pod to get its IP: a pod on another spoke joins the slice, and its export
// is registered, only some time after it starts.
func waitForSliceIP(resolve resolver, host string) string {
	for attempt := 1; ; attempt++ {
		ip, err := resolve(host)
		if err == nil {
			return ip
		}
		if attempt%15 == 1 {
			klog.Infof("waiting for slice address of %s: %v", host, err)
		}
		time.Sleep(sliceLookupRetryInterval)
	}
}

// distributedNodes returns the node lines ("<pod> <address> <port> <bus port>") the
// init script reads, and the initial master lines (ordinal 0 of every shard).
func distributedNodes(dbName, governingDNS string, shards, replicas int, resolve resolver) (nodes, masters []string) {
	for shard := 0; shard < shards; shard++ {
		for ordinal := 0; ordinal < replicas; ordinal++ {
			podName := fmt.Sprintf("%s-shard%d-%d", dbName, shard, ordinal)
			ip := waitForSliceIP(resolve, fmt.Sprintf("%s.%s", podName, governingDNS))
			line := fmt.Sprintf("%s %s %d %d", podName, ip, kubedb.RedisDatabasePort, kubedb.RedisGossipPort)
			nodes = append(nodes, line)
			if ordinal == 0 {
				masters = append(masters, line)
			}
		}
	}
	return nodes, masters
}

// runDistributed is RunRedisNodeFinder for a distributed Redis. It never reads the
// Kubernetes API: the counts come from env and the addresses from slice DNS.
func (r *RedisdNodeFinder) runDistributed() {
	shards, err := requiredIntEnv(envClusterShards)
	if err != nil {
		klog.Fatalln(err)
	}
	replicas, err := requiredIntEnv(envClusterReplicas)
	if err != nil {
		klog.Fatalln(err)
	}
	if r.dbGoverningServiceName == "" {
		klog.Fatalln("env DATABASE_GOVERNING_SERVICE is empty")
	}

	r.writeInfoToFile(r.masterFile, shards)
	r.writeInfoToFile(r.slaveFile, replicas-1)

	nodes, masters := distributedNodes(r.RedisName, r.dbGoverningServiceName, shards, replicas, lookupFirstIP)
	r.writePodDNSToFile(r.NodesFile, nodes)
	r.writePodDNSToFile(r.initialMasterNodesFile, masters)
	// The nodes announce their slice IP: cluster bus peers on other clusters can not
	// resolve the in-cluster hostnames.
	r.writeEndpointTypeToFile(r.endpointTypeFile, v1.PreferredEndpointTypeIP)
}
