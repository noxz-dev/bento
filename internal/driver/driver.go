// Package driver opens the engine that manages tenants on a stateful server.
package driver

import (
	"context"

	"bento/internal/core"
	"bento/internal/driver/clickhouse"
	"bento/internal/driver/internal/engine"
	"bento/internal/driver/mongodb"
	"bento/internal/driver/postgres"
	"bento/internal/driver/rabbitmq"
)

// Factory opens drivers for one installation.
type Factory struct{ naming core.Naming }

// NewFactory needs the installation's naming, because every database, user and
// vhost carries its prefix.
func NewFactory(n core.Naming) core.DriverFactory { return Factory{naming: n} }

// Open never talks to the server; the first call on the driver does. Check
// reports whether the server can be reached.
func (f Factory) Open(_ context.Context, dep core.Dependency, target core.ServerTarget) (core.Driver, error) {
	s := engine.Server{Naming: f.naming, Dep: dep, Target: target}
	switch dep.Engine {
	case core.EnginePostgres:
		return postgres.Open(s)
	case core.EngineMongoDB:
		return mongodb.Open(s)
	case core.EngineClickHouse:
		return clickhouse.Open(s)
	case core.EngineRabbitMQ:
		return rabbitmq.Open(s)
	default:
		return nil, core.Errorf(core.ReasonCatalogInvalid, "dependency %s has the unknown engine %q", dep.Name, dep.Engine)
	}
}
