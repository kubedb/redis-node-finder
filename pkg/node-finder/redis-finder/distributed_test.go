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
	"reflect"
	"testing"
)

func TestDistributedNodes(t *testing.T) {
	ips := map[string]string{}
	n := 0
	resolve := func(host string) (string, error) {
		if _, ok := ips[host]; !ok {
			n++
			ips[host] = fmt.Sprintf("10.1.1.%d", n)
		}
		return ips[host], nil
	}
	nodes, masters := distributedNodes("rd", "rd-pods.demo.svc.slice.local", 3, 2, resolve)
	if len(nodes) != 6 {
		t.Fatalf("want 6 nodes, got %v", nodes)
	}
	if nodes[0] != "rd-shard0-0 10.1.1.1 6379 16379" {
		t.Fatalf("first node line = %q", nodes[0])
	}
	want := []string{"rd-shard0-0 10.1.1.1 6379 16379", "rd-shard1-0 10.1.1.3 6379 16379", "rd-shard2-0 10.1.1.5 6379 16379"}
	if !reflect.DeepEqual(masters, want) {
		t.Fatalf("masters = %v, want %v", masters, want)
	}
	if _, ok := ips["rd-shard1-1.rd-pods.demo.svc.slice.local"]; !ok {
		t.Fatalf("nodes must be looked up by their slice names, looked up %v", ips)
	}
}

func TestRequiredIntEnv(t *testing.T) {
	t.Setenv(envClusterShards, "3")
	if v, err := requiredIntEnv(envClusterShards); err != nil || v != 3 {
		t.Fatalf("got %d, %v", v, err)
	}
	t.Setenv(envClusterShards, "zero")
	if _, err := requiredIntEnv(envClusterShards); err == nil {
		t.Fatal("want an error for a non-numeric value")
	}
}
