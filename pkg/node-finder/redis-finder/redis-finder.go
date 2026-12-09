/*
Copyright AppsCode Inc. and Contributors.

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
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"kubedb.dev/apimachinery/apis/kubedb"
	v1 "kubedb.dev/apimachinery/apis/kubedb/v1"
	cs "kubedb.dev/apimachinery/client/clientset/versioned"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	v2 "k8s.io/client-go/kubernetes/typed/core/v1"
	restclient "k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	v3 "kmodules.xyz/client-go/core/v1"
	"kmodules.xyz/client-go/tools/clientcmd"
	psc "kubeops.dev/petset/client/clientset/versioned"
)

type RedisdNodeFinder struct {
	Namespace              string
	dbGoverningServiceName string
	RedisPort              int32
	dbClient               *cs.Clientset
	psClient               *psc.Clientset
	coreV1Client           *v2.CoreV1Client
	RedisName              string
	PodName                string
	masterFile             string
	slaveFile              string
	NodesFile              string
	initialMasterNodesFile string
	endpointTypeFile       string
}

func New(masterFile string, slaveFile string, nodesFile string, initialMasterNodesFile string, endpointTypeFile string) *RedisdNodeFinder {
	kubeConfig, err := restclient.InClusterConfig()
	if err != nil {
		klog.Fatalln(err)
	}
	clientcmd.Fix(kubeConfig)
	dbClient, err := cs.NewForConfig(kubeConfig)
	if err != nil {
		klog.Fatalln(err)
	}

	psClient, err := psc.NewForConfig(kubeConfig)
	if err != nil {
		klog.Fatalln(err)
	}

	coreV1Client, err := v2.NewForConfig(kubeConfig)
	if err != nil {
		klog.Fatalln(err)
	}

	namespace := os.Getenv("NAMESPACE")

	envKeyDbName := "DATABASE_NAME"
	envKeyGovService := "DATABASE_GOVERNING_SERVICE"
	envKeyPodName := "HOSTNAME"
	podName := os.Getenv(envKeyPodName)
	RedisName := os.Getenv(envKeyDbName)
	dbGoverningServiceName := os.Getenv(envKeyGovService)

	return &RedisdNodeFinder{
		dbClient:               dbClient,
		psClient:               psClient,
		coreV1Client:           coreV1Client,
		Namespace:              namespace,
		RedisName:              RedisName,
		PodName:                podName,
		dbGoverningServiceName: dbGoverningServiceName,
		masterFile:             masterFile,
		slaveFile:              slaveFile,
		NodesFile:              nodesFile,
		initialMasterNodesFile: initialMasterNodesFile,
		endpointTypeFile:       endpointTypeFile,
	}
}

// RunRedisNodeFinder get Redis DB object and extract shard/replica count, and initial master nodes name and write them to given
// file name in /tmp directory. The call is made from init script, so it will write to tmp/ directory
// The init script then use those value to provision the db object with right configuration and the init
// script also has updated information during pod restart
func (r *RedisdNodeFinder) RunRedisNodeFinder() {
	if IsDistributed() {
		r.runDistributed()
		return
	}
	db, err := r.dbClient.KubedbV1().Redises(r.Namespace).Get(context.TODO(), r.RedisName, metav1.GetOptions{})
	if err != nil {
		klog.Fatalln(err)
		return
	}
	dbShardCount := int(*db.Spec.Cluster.Shards)
	dbReplicaCount := int(*db.Spec.Cluster.Replicas)

	r.writeInfoToFile(r.masterFile, dbShardCount)
	r.writeInfoToFile(r.slaveFile, dbReplicaCount-1)

	r.waitUntilAllPodGetItsIP(db)

	preferredEndpointType := v1.PreferredEndpointTypeIP

	dnsInfo, err := r.getAnnounces(db)
	if err != nil {
		internalDnsInfo := make([]string, 0)
		tookCurrentPodInfo := false
		for shardNo := 0; shardNo < dbShardCount; shardNo++ {
			shardName := fmt.Sprintf("%s-shard%d", r.RedisName, shardNo)
			petset, err := r.psClient.AppsV1().PetSets(r.Namespace).Get(context.TODO(), shardName, metav1.GetOptions{})
			if err != nil {
				klog.Infoln(err)
			}
			for podNo := 0; podNo < dbReplicaCount; podNo++ {
				podName := fmt.Sprintf("%s-%d", shardName, podNo)
				if podName == r.PodName {
					tookCurrentPodInfo = true
				}

				pod, err := r.coreV1Client.Pods(db.Namespace).Get(context.TODO(), podName, metav1.GetOptions{})
				if err != nil {
					return
				}
				dnsName := pod.Status.PodIP

				dbPort, dbBusPort := kubedb.RedisDatabasePort, kubedb.RedisGossipPort
				if petset != nil && petset.Spec.Template.Spec.Containers != nil {
					for _, container := range petset.Spec.Template.Spec.Containers {
						if container.Name != kubedb.RedisContainerName {
							continue
						}
						for _, port := range container.Ports {
							switch port.Name {
							case kubedb.RedisDatabasePortName:
								dbPort = int(port.ContainerPort)
							case kubedb.RedisGossipPortName:
								dbBusPort = int(port.ContainerPort)
							}
						}
					}
				}
				internalDnsInfo = append(internalDnsInfo, fmt.Sprintf("%s %s %d %d", podName, dnsName, dbPort, dbBusPort))
			}
		}
		if !tookCurrentPodInfo {
			pod, err := r.coreV1Client.Pods(db.Namespace).Get(context.TODO(), r.PodName, metav1.GetOptions{})
			if err != nil {
				klog.Fatalln(err)
				return
			}
			dnsName := pod.Status.PodIP

			dbPort, dbBusPort := kubedb.RedisDatabasePort, kubedb.RedisGossipPort

			rdCont := v3.GetContainerByName(pod.Spec.Containers, kubedb.RedisContainerName)
			for _, port := range rdCont.Ports {
				switch port.Name {
				case kubedb.RedisDatabasePortName:
					dbPort = int(port.ContainerPort)
				case kubedb.RedisGossipPortName:
					dbBusPort = int(port.ContainerPort)
				}
			}
			internalDnsInfo = append(internalDnsInfo, fmt.Sprintf("%s %s %d %d", r.PodName, dnsName, dbPort, dbBusPort))
		}
		dnsInfo = internalDnsInfo
	} else {
		preferredEndpointType = db.Spec.Cluster.Announce.Type
	}

	r.writePodDNSToFile(r.NodesFile, dnsInfo)

	var masterNodes []string
	for _, currPodDNS := range dnsInfo {
		infos := strings.Split(currPodDNS, " ")
		podName := infos[0]
		podNum := strings.Split(podName, "-")
		if strings.Compare(podNum[len(podNum)-1], "0") == 0 {
			masterNodes = append(masterNodes, currPodDNS)
		}
	}
	r.writePodDNSToFile(r.initialMasterNodesFile, masterNodes)

	r.writeEndpointTypeToFile(r.endpointTypeFile, preferredEndpointType)
}

func (r *RedisdNodeFinder) writeInfoToFile(filename string, count int) {
	filePath := fmt.Sprintf("/tmp/%s", filename)
	file, err := os.Create(filePath)
	if err != nil {
		klog.Fatalln(err)
		return
	}
	defer func(file *os.File) {
		err := file.Close()
		if err != nil {
			klog.Fatalln(err)
		}
	}(file)
	_, err = fmt.Fprintf(file, "%d\n", count)
	if err != nil {
		klog.Fatalln(err)
	}
}

func (r *RedisdNodeFinder) writePodDNSToFile(filename string, dnsNames []string) {
	filePath := fmt.Sprintf("/tmp/%s", filename)
	file, err := os.Create(filePath)
	if err != nil {
		klog.Fatalln(err)
		return
	}
	defer func(file *os.File) {
		err := file.Close()
		if err != nil {
			klog.Fatalln(err)
		}
	}(file)
	for _, dns := range dnsNames {
		_, err = file.WriteString(dns + "\n")
		if err != nil {
			klog.Fatalln(err)
			return
		}
	}
}

func (r *RedisdNodeFinder) writeEndpointTypeToFile(filename string, endpointType v1.PreferredEndpointType) {
	filePath := fmt.Sprintf("/tmp/%s", filename)
	file, err := os.Create(filePath)
	if err != nil {
		klog.Fatalln(err)
		return
	}
	defer func(file *os.File) {
		err := file.Close()
		if err != nil {
			klog.Fatalln(err)
		}
	}(file)
	_, err = file.WriteString(string(endpointType))
	if err != nil {
		klog.Fatalln(err)
		return
	}
}

func (r *RedisdNodeFinder) getAnnounces(rd *v1.Redis) ([]string, error) {
	if rd.Spec.Cluster.Announce == nil || rd.Spec.Cluster.Announce.Shards == nil {
		return []string{}, errors.New("cluster or announce shards is empty")
	}
	announceList := rd.Spec.Cluster.Announce.Shards

	prfrdEnType := rd.Spec.Cluster.Announce.Type

	if len(announceList) < int(*rd.Spec.Cluster.Shards) {
		return []string{}, errors.New("invalid cluster or announce shards")
	}

	dnsInfo := make([]string, 0)
	tookCurrentPodInfo := false

	for i := range *rd.Spec.Cluster.Shards {
		if len(announceList[i].Endpoints) < int(*rd.Spec.Cluster.Replicas) {
			return []string{}, errors.New("invalid cluster or announce shards")
		}
		shardName := fmt.Sprintf("%s-shard%d", r.RedisName, i)
		for j := range *rd.Spec.Cluster.Replicas {
			podName := fmt.Sprintf("%s-%d", shardName, j)

			pod, err := r.coreV1Client.Pods(rd.Namespace).Get(context.TODO(), podName, metav1.GetOptions{})
			if err != nil {
				klog.Fatalln(err)
				return []string{}, fmt.Errorf("pod not found: %s/%s", rd.Namespace, podName)
			}
			if podName == r.PodName {
				tookCurrentPodInfo = true
			}

			host, port, busPort, err := parseAnnounceEndpoint(announceList[i].Endpoints[j])
			if err != nil {
				return nil, fmt.Errorf("invalid announce endpoint for pod %s: %w", podName, err)
			}
			dnsInfo = append(dnsInfo, fmt.Sprintf("%s %s %s %s %s", podName, host, port, busPort, pod.Status.PodIP))
		}
	}

	if !tookCurrentPodInfo {
		pod, err := r.coreV1Client.Pods(rd.Namespace).Get(context.TODO(), r.PodName, metav1.GetOptions{})
		if err != nil {
			klog.Fatalln(err)
			return []string{}, fmt.Errorf("pod not found: %s/%s", rd.Namespace, r.PodName)
		}
		shardPodSeqSplit := strings.Split(r.PodName, "-")
		podSeqNum, err := strconv.Atoi(shardPodSeqSplit[len(shardPodSeqSplit)-1])
		if err != nil {
			return nil, err
		}
		shardNameSeqSplit := strings.Split(shardPodSeqSplit[len(shardPodSeqSplit)-2], "shard")
		shardSeq, err := strconv.Atoi(shardNameSeqSplit[len(shardNameSeqSplit)-1])
		if err != nil {
			return nil, err
		}
		if len(announceList) <= shardSeq || len(announceList[shardSeq].Endpoints) <= podSeqNum {
			host := fmt.Sprintf("%s.%s-pods.%s.svc", r.PodName, r.RedisName, r.Namespace)
			port := "6379"
			busPort := "16379"
			if prfrdEnType == v1.PreferredEndpointTypeIP {
				host = pod.Status.PodIP
			}
			dnsInfo = append(dnsInfo, fmt.Sprintf("%s %s %s %s %s", r.PodName, host, port, busPort, pod.Status.PodIP))
		} else {
			host, port, busPort, err := parseAnnounceEndpoint(announceList[shardSeq].Endpoints[podSeqNum])
			if err != nil {
				return nil, fmt.Errorf("invalid announce endpoint for pod %s: %w", r.PodName, err)
			}
			dnsInfo = append(dnsInfo, fmt.Sprintf("%s %s %s %s %s", r.PodName, host, port, busPort, pod.Status.PodIP))
		}
	}
	return dnsInfo, nil
}

func parseAnnounceEndpoint(value string) (host, port, busPort string, err error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", "", errors.New("endpoint is empty")
	}

	port = strconv.Itoa(int(kubedb.RedisDatabasePort))
	busPort = strconv.Itoa(int(kubedb.RedisGossipPort))
	hostPort := value
	if at := strings.LastIndex(hostPort, "@"); at >= 0 {
		if strings.Count(hostPort, "@") != 1 || at == 0 || at == len(hostPort)-1 {
			return "", "", "", fmt.Errorf("expected host[:port][@bus-port], got %q", value)
		}
		busPort = hostPort[at+1:]
		hostPort = hostPort[:at]
	}
	if !validTCPPort(busPort) {
		return "", "", "", fmt.Errorf("invalid bus port %q", busPort)
	}

	switch {
	case strings.HasPrefix(hostPort, "["):
		host, port, err = net.SplitHostPort(hostPort)
		if err != nil {
			return "", "", "", fmt.Errorf("invalid endpoint %q: %w", value, err)
		}
	case strings.Count(hostPort, ":") == 1:
		parts := strings.SplitN(hostPort, ":", 2)
		host, port = parts[0], parts[1]
	case strings.Contains(hostPort, ":"):
		// Unbracketed IPv6 is accepted as a host-only endpoint. An IPv6
		// endpoint with an explicit port must use [addr]:port.
		host = hostPort
	default:
		host = hostPort
	}
	if host == "" {
		return "", "", "", errors.New("host is empty")
	}
	if !validTCPPort(port) {
		return "", "", "", fmt.Errorf("invalid port %q", port)
	}
	return host, port, busPort, nil
}

func validTCPPort(value string) bool {
	port, err := strconv.Atoi(value)
	return err == nil && port > 0 && port <= 65535
}

func (r *RedisdNodeFinder) waitUntilAllPodGetItsIP(rd *v1.Redis) {
	assignedIpForAll := false
	dbShardCount := int(*rd.Spec.Cluster.Shards)
	dbReplicaCount := int(*rd.Spec.Cluster.Replicas)
	for !assignedIpForAll {
		assignedIpForAll = true
		for shardNo := 0; shardNo < dbShardCount; shardNo++ {
			shardName := fmt.Sprintf("%s-shard%d", r.RedisName, shardNo)
			for podNo := 0; podNo < dbReplicaCount; podNo++ {
				podName := fmt.Sprintf("%s-%d", shardName, podNo)
				pod, err := r.coreV1Client.Pods(rd.Namespace).Get(context.TODO(), podName, metav1.GetOptions{})
				if err != nil || pod.Status.PodIP == "" {
					assignedIpForAll = false
					break
				}
			}
		}
	}
}
