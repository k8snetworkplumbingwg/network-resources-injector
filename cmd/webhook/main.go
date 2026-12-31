// Copyright (c) 2019 Intel Corporation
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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/golang/glog"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/k8snetworkplumbingwg/network-resources-injector/pkg/controlswitches"
	netcache "github.com/k8snetworkplumbingwg/network-resources-injector/pkg/tools"
	"github.com/k8snetworkplumbingwg/network-resources-injector/pkg/userdefinedinjections"
	"github.com/k8snetworkplumbingwg/network-resources-injector/pkg/webhook"
)

const (
	defaultClientCa          = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	controlSwitchesConfigMap = "nri-control-switches"
)

func main() {
	var namespace string
	var clientCAPaths webhook.ClientCAFlags
	var listening atomic.Bool

	/* load configuration */
	port := flag.Int("port", 8443, "The port on which to serve.")
	address := flag.String("bind-address", "0.0.0.0", "The IP address on which to listen for the --port port.")
	cert := flag.String("tls-cert-file", "cert.pem", "File containing the default x509 Certificate for HTTPS.")
	key := flag.String("tls-private-key-file", "key.pem", "File containing the default x509 private key matching --tls-cert-file.")
	insecure := flag.Bool("insecure", false, "Disable adding client CA to server TLS endpoint --insecure")
	flag.Var(&clientCAPaths, "client-ca", "File containing client CA. This flag is repeatable if more than one client CA needs to be added to server")
	healthCheckPort := flag.Int("health-check-port", 8444, "The port to use for health check monitoring")
	enableHTTP2 := flag.Bool("enable-http2", false, "If HTTP/2 should be enabled for the webhook server.")
	tlsCipherSuites := flag.String("tls-cipher-suites", "",
		"Comma-separated list of TLS 1.2 and earlier cipher suites (for example TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256). Insecure cipher suites are rejected. If empty, uses Go runtime defaults.")
	tlsMinVersion := flag.String("tls-min-version", "",
		"Minimum TLS version (VersionTLS12, VersionTLS13). Values below VersionTLS12 are rejected. If empty, uses component-base default (VersionTLS12).")
	tlsCurvePreferences := flag.String("tls-curve-preferences", "",
		"Comma-separated list of numeric Go crypto/tls CurveID values, "+
			"as the allowed key exchange mechanisms for the server. "+
			"The supported values depend on the Go version used. "+
			"See https://pkg.go.dev/crypto/tls#CurveID for values supported for each Go version. "+
			"If empty, uses Go runtime defaults.")

	// do initialization of control switches flags
	controlSwitches := controlswitches.SetupControlSwitchesFlags()

	// at the end when all flags are declared parse it
	flag.Parse()

	// initialize all control switches structures
	controlSwitches.InitControlSwitches()
	glog.Infof("controlSwitches: %+v", *controlSwitches)

	if !isValidPort(*port) {
		glog.Fatalf("invalid port number. Choose between 1024 and 65535")
	}

	if !controlSwitches.IsResourcesNameEnabled() {
		glog.Fatalf("Input argument for resourceName cannot be empty.")
	}

	if *address == "" || *cert == "" || *key == "" {
		glog.Fatalf("input argument(s) not defined correctly")
	}

	if len(clientCAPaths) == 0 {
		clientCAPaths = append(clientCAPaths, defaultClientCa)
	}

	if namespace = os.Getenv("NAMESPACE"); namespace == "" {
		namespace = "kube-system"
	}

	if !isValidPort(*healthCheckPort) {
		glog.Fatalf("Invalid health check port number. Choose between 1024 and 65535")
	}
	if *healthCheckPort == *port {
		glog.Fatalf("Health check port should be different from port")
	}

	glog.Infof("starting mutating admission controller for network resources injection")

	keyPair, err := webhook.NewTLSKeypairReloader(*cert, *key)
	if err != nil {
		glog.Fatalf("error load certificate: %s", err.Error())
	}

	clientCaPool, err := webhook.NewClientCertPool(&clientCAPaths, *insecure)
	if err != nil {
		glog.Fatalf("error loading client CA pool: '%s'", err.Error())
	}

	cipherSuites, err := webhook.ParseTLSCipherSuites(*tlsCipherSuites)
	if err != nil {
		glog.Fatalf("invalid tls-cipher-suites flag: %v", err)
	}

	minVersion, err := webhook.TLSVersionToGo(*tlsMinVersion)
	if err != nil {
		glog.Fatalf("invalid tls-min-version flag: %v", err)
	}

	curvePreferences, err := webhook.ParseCurvePreferences(*tlsCurvePreferences)
	if err != nil {
		glog.Fatalf("Error parsing TLS curve preferences: %v", err)
	}

	glog.Infof("TLS config: minVersion=%#x, cipherSuites=%v, curvePreferences=%v", minVersion, cipherSuites, curvePreferences)

	/* init API client */
	clientset := webhook.SetupInClusterClient()

	// initialize webhook with controlSwitches
	webhook.SetControlSwitches(controlSwitches)

	// initialize webhook with cache
	netAnnotationCache := netcache.Create()
	nadCacheSynced := netAnnotationCache.Start()
	webhook.SetNetAttachDefCache(netAnnotationCache)

	userInjections := userdefinedinjections.CreateUserInjectionsStructure()
	webhook.SetUserInjectionStructure(userInjections)

	go func() {
		addr := fmt.Sprintf("%s:%d", *address, *healthCheckPort)
		mux := http.NewServeMux()

		mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})

		mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
			switch {
			case !listening.Load():
				http.Error(w, "admission port not listening", http.StatusServiceUnavailable)
			case !nadCacheSynced():
				http.Error(w, "net-attach-def cache not synced", http.StatusServiceUnavailable)
			default:
				w.WriteHeader(http.StatusOK)
			}
		})

		err := http.ListenAndServe(addr, mux)
		if err != nil {
			glog.Fatalf("error starting health check server: %v", err)
		}
	}()

	go func() {
		/* register handlers */
		var httpServer *http.Server

		http.HandleFunc("/mutate", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mutate" {
				http.NotFound(w, r)
				return
			}
			if r.Method != http.MethodPost {
				http.Error(w, "Invalid HTTP verb requested", http.StatusMethodNotAllowed)
				return
			}
			webhook.MutateHandler(w, r)
		})

		/* start serving */
		// IdleTimeout must be longer than the 90 seconds after which kube-apiserver closes idle connections,
		// so that it never reuses a connection that is being closed here. It defaults to ReadTimeout.
		httpServer = &http.Server{
			Addr:              fmt.Sprintf("%s:%d", *address, *port),
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    1 << 20,
			ReadHeaderTimeout: 1 * time.Second,
			TLSConfig: &tls.Config{
				ClientAuth:       webhook.GetClientAuth(*insecure),
				MinVersion:       minVersion,
				ClientCAs:        clientCaPool.GetCertPool(),
				CipherSuites:     cipherSuites,
				CurvePreferences: curvePreferences,
				GetCertificate:   keyPair.GetCertificateFunc(),
			},
			// CVE-2023-39325 https://github.com/golang/go/issues/63417
			TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		}

		if *enableHTTP2 {
			httpServer.TLSNextProto = nil
		}

		ln, err := net.Listen("tcp", httpServer.Addr)
		if err != nil {
			glog.Fatalf("error listening on %s: %v", httpServer.Addr, err)
		}
		listening.Store(true)
		if err := httpServer.ServeTLS(ln, "", ""); err != nil {
			glog.Fatalf("error starting web server: %v", err)
		}
	}()

	/* watch the cert file and restart http sever if the file updated. */
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		glog.Fatalf("error starting fsnotify watcher: %v", err)
	}
	defer func() {
		if err := watcher.Close(); err != nil {
			glog.Errorf("error closing fsnotify watcher: %v", err)
		}
	}()

	certUpdated := false
	keyUpdated := false
	if err := watcher.Add(*cert); err != nil {
		glog.Fatalf("error adding cert file to watcher: %v", err)
	}
	if err := watcher.Add(*key); err != nil {
		glog.Fatalf("error adding key file to watcher: %v", err)
	}

	for {
		select {
		case event, ok := <-watcher.Events:
			if !ok {
				continue
			}
			glog.V(2).Infof("watcher event: %v", event)
			mask := fsnotify.Create | fsnotify.Rename | fsnotify.Remove |
				fsnotify.Write | fsnotify.Chmod
			if (event.Op & mask) != 0 {
				glog.V(2).Infof("modified file: %v", event.Name)
				if event.Name == *cert {
					certUpdated = true
					if err := watcher.Add(*cert); err != nil {
						glog.Errorf("error re-adding cert file to watcher: %v", err)
					}
				}
				if event.Name == *key {
					keyUpdated = true
					if err := watcher.Add(*key); err != nil {
						glog.Errorf("error re-adding key file to watcher: %v", err)
					}
				}
				if keyUpdated && certUpdated {
					if err := keyPair.Reload(); err != nil {
						glog.Fatalf("Failed to reload certificate: %v", err)
					}
					certUpdated = false
					keyUpdated = false
				}
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				continue
			}
			glog.Infof("watcher error: %v", err)
		case <-time.After(30 * time.Second):
			cm, err := clientset.CoreV1().ConfigMaps(namespace).Get(
				context.Background(), controlSwitchesConfigMap, metav1.GetOptions{})
			// only in case of API errors report an error and do not restore default values
			if err != nil && !errors.IsNotFound(err) {
				glog.Warningf("Error getting control switches configmap %s", err.Error())
				continue
			}

			// to be called each time when map is present or not (in that case to restore default values)
			controlSwitches.ProcessControlSwitchesConfigMap(cm)
			userInjections.SetUserDefinedInjections(cm)
		}
	}

	// TODO: find a way to stop cache, should we run the above block in a go routine and make main module
	// to respond to terminate singal ?
}

func isValidPort(port int) bool {
	if port < 1024 || port > 65535 {
		return false
	}
	return true
}
