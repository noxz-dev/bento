package driver_test

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"bento/internal/core"
	"bento/internal/driver"
)

var tenant = core.Tenant{Env: "abc123", Databases: []string{"app"}, Password: "p@ss/word"}

func target(secure bool) core.ServerTarget {
	return core.ServerTarget{Addr: func(port int) string { return fmt.Sprintf("server.invalid:%d", port) }, TLS: secure}
}

func TestOutputs(t *testing.T) {
	const login = "env_abc123:p%40ss%2Fword@db"
	for _, test := range []struct {
		name   string
		dep    core.Dependency
		secure bool
		want   map[string]string
	}{
		{"postgres", core.Dependency{Engine: core.EnginePostgres, Ports: []int{5432}}, false, map[string]string{
			"host": "db", "port": "5432", "user": "env_abc123", "password": "p@ss/word", "app.name": "env_abc123_app",
			"url":     "postgres://" + login + ":5432/env_abc123_app?sslmode=disable",
			"app.url": "postgres://" + login + ":5432/env_abc123_app?sslmode=disable",
		}},
		{"postgres with TLS", core.Dependency{Engine: core.EnginePostgres, Ports: []int{5432}}, true, map[string]string{
			"url": "postgres://" + login + ":5432/env_abc123_app?sslmode=require",
		}},
		{"mongodb", core.Dependency{Engine: core.EngineMongoDB, Ports: []int{27017}}, false, map[string]string{
			"url": "mongodb://" + login + ":27017/env_abc123_app?authSource=admin&directConnection=true",
		}},
		{"mongodb with TLS", core.Dependency{Engine: core.EngineMongoDB, Ports: []int{27017}}, true, map[string]string{
			"url": "mongodb://" + login + ":27017/env_abc123_app?authSource=admin&directConnection=true&tls=true",
		}},
		{"clickhouse", core.Dependency{Engine: core.EngineClickHouse, Ports: []int{8123, 9000}}, false, map[string]string{
			"port": "8123", "url": "http://" + login + ":8123/env_abc123_app",
			"app.native_url": "clickhouse://" + login + ":9000/env_abc123_app",
		}},
		{"clickhouse, native port first", core.Dependency{Engine: core.EngineClickHouse, Ports: []int{9000, 8123}}, false, map[string]string{
			"port": "9000", "url": "http://" + login + ":8123/env_abc123_app",
			"app.native_url": "clickhouse://" + login + ":9000/env_abc123_app",
		}},
		{"clickhouse, unusual ports", core.Dependency{Engine: core.EngineClickHouse, Ports: []int{18123, 19000}}, false, map[string]string{
			"url": "http://" + login + ":18123/env_abc123_app", "app.native_url": "clickhouse://" + login + ":19000/env_abc123_app",
		}},
		{"clickhouse with TLS", core.Dependency{Engine: core.EngineClickHouse, Ports: []int{8443, 9440}}, true, map[string]string{
			"url": "https://" + login + ":8443/env_abc123_app", "app.native_url": "clickhouse://" + login + ":9440/env_abc123_app?secure=true",
		}},
		{"rabbitmq", core.Dependency{Engine: core.EngineRabbitMQ, Ports: []int{5672, 15672}}, false, map[string]string{
			"port": "5672", "vhost": "env-abc123", "url": "amqp://" + login + ":5672/env-abc123",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			d, err := driver.NewFactory(core.Naming{Prefix: "env"}).Open(t.Context(), test.dep, target(test.secure))
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			out := d.Outputs("db", tenant)
			for key, want := range test.want {
				if out[key].V != want {
					t.Errorf("%s = %q, want %q", key, out[key].V, want)
				}
			}
		})
	}
}

func TestUnknownEngine(t *testing.T) {
	_, err := driver.NewFactory(core.Naming{Prefix: "env"}).Open(t.Context(), core.Dependency{Name: "x", Engine: "mysql"}, target(false))
	if !core.IsReason(err, core.ReasonCatalogInvalid) {
		t.Errorf("got %v", err)
	}
}

func TestOpenDoesNotDial(t *testing.T) {
	for _, engine := range []core.Engine{core.EnginePostgres, core.EngineMongoDB, core.EngineClickHouse, core.EngineRabbitMQ} {
		t.Run(string(engine), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				to := target(false)
				to.Dial = func(context.Context, string, string) (net.Conn, error) {
					t.Error("dialled")
					return nil, io.EOF
				}
				d, err := driver.NewFactory(core.Naming{Prefix: "env"}).Open(t.Context(), core.Dependency{Name: "x", Engine: engine, Ports: []int{1, 2}}, to)
				if err != nil {
					t.Fatal(err)
				}
				d.Outputs("db", tenant)
				synctest.Wait()
				if err := d.Close(); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// TestTLS shows that every driver asks for the fixed name in the certificate
// and trusts the given CA: the handshake completes, and only then does the
// server, which speaks none of the protocols, end the call.
func TestTLS(t *testing.T) {
	cert := httptest.NewUnstartedServer(nil)
	cert.StartTLS()
	defer cert.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate().Raw})
	for _, engine := range []core.Engine{core.EnginePostgres, core.EngineMongoDB, core.EngineClickHouse, core.EngineRabbitMQ} {
		t.Run(string(engine), func(t *testing.T) {
			handshake := make(chan error, 1)
			d, err := driver.NewFactory(core.Naming{Prefix: "env"}).Open(t.Context(), core.Dependency{Name: "x", Engine: engine, Ports: []int{1, 2}}, core.ServerTarget{
				Addr: func(port int) string { return fmt.Sprintf("example.com:%d", port) }, TLS: true, CA: ca, AdminUser: "a", AdminPass: "b",
				Dial: func(context.Context, string, string) (net.Conn, error) {
					near, far := net.Pipe()
					go func() {
						if engine == core.EnginePostgres { // asks for TLS in the clear first
							io.ReadFull(far, make([]byte, 8))
							far.Write([]byte("S"))
						}
						server := tls.Server(far, &tls.Config{Certificates: cert.TLS.Certificates})
						err := server.Handshake()
						select {
						case handshake <- err:
						default:
						}
						far.Close()
					}()
					return near, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			ctx, cancel := context.WithCancel(t.Context())
			checked := make(chan error, 1)
			go func() { checked <- d.Check(ctx) }()
			if err := <-handshake; err != nil {
				t.Errorf("handshake: %v", err)
			}
			cancel()
			if err := <-checked; !core.IsReason(err, core.ReasonSharedServerDown) {
				t.Errorf("check: %v", err)
			}
		})
	}
}
