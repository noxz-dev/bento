package mongodb_test

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"bento/internal/core"
	"bento/internal/driver"
	"bento/internal/driver/drivertest"
)

type session struct{ db *mongo.Database }

func (s session) Close() error { return s.db.Client().Disconnect(context.Background()) }

func (s session) Put(ctx context.Context, key, value string) error {
	_, err := s.db.Collection("kv").InsertOne(ctx, bson.D{{Key: "_id", Value: key}, {Key: "v", Value: value}})
	return err
}

func (s session) Get(ctx context.Context, key string) (string, error) {
	var doc struct{ V string }
	err := s.db.Collection("kv").FindOne(ctx, bson.D{{Key: "_id", Value: key}}).Decode(&doc)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return "", drivertest.ErrNoKey
	}
	return doc.V, err
}

type dialer struct{ *drivertest.Container }

func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.Dial(ctx, network, addr)
}

func TestMongoDB(t *testing.T) {
	server := drivertest.Start(t, "mongo:7.0", []int{27017}, "-e", "MONGO_INITDB_ROOT_USERNAME="+drivertest.AdminUser, "-e", "MONGO_INITDB_ROOT_PASSWORD="+drivertest.AdminPass)
	open := func(t *testing.T, n core.Naming, target core.ServerTarget) core.Driver {
		t.Helper()
		d, err := driver.NewFactory(n).Open(t.Context(), core.Dependency{Name: "mongodb", Engine: core.EngineMongoDB, Ports: []int{27017}}, target)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	login := func(_ context.Context, url string) (session, error) {
		opts := options.Client().ApplyURI(url).SetDialer(dialer{server}).SetMaxPoolSize(1).SetServerSelectionTimeout(5 * time.Second)
		client, err := mongo.Connect(opts)
		if err != nil {
			return session{}, err
		}
		return session{client.Database(databaseOf(url))}, nil
	}
	naming := core.Naming{Prefix: "env"}
	d := open(t, naming, server.Target())
	defer d.Close()
	drivertest.Ready(t, d)

	drivertest.Contract(t, drivertest.Subject{
		Open: func(t *testing.T, n core.Naming) core.Driver { return open(t, n, server.Target()) },
		OpenBroken: func(t *testing.T, n core.Naming, after int) core.Driver {
			target := server.Target()
			target.Dial = drivertest.CutAfter(target.Dial, after)
			return open(t, n, target)
		},
		Login: func(ctx context.Context, url string) (drivertest.Session, error) { return login(ctx, url) },
	})

	t.Run("UserHasNoServerRights", func(t *testing.T) {
		tenant := core.Tenant{Env: "aaaaaa", Databases: []string{"app"}, Password: "pa"}
		if err := d.Create(t.Context(), tenant); err != nil {
			t.Fatal(err)
		}
		defer d.Remove(context.WithoutCancel(t.Context()), tenant.Env)
		s, err := login(t.Context(), d.Outputs("mongodb", tenant)["url"].V)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		role := bson.A{bson.D{{Key: "role", Value: "root"}, {Key: "db", Value: "admin"}}}
		for name, try := range map[string]error{
			"create a user":  s.db.RunCommand(t.Context(), bson.D{{Key: "createUser", Value: "x"}, {Key: "pwd", Value: "x"}, {Key: "roles", Value: bson.A{}}}).Err(),
			"raise own role": s.db.Client().Database("admin").RunCommand(t.Context(), bson.D{{Key: "grantRolesToUser", Value: "env_aaaaaa"}, {Key: "roles", Value: role}}).Err(),
			"see operations": s.db.Client().Database("admin").RunCommand(t.Context(), bson.D{{Key: "currentOp", Value: 1}, {Key: "$all", Value: true}}).Err(),
		} {
			if try == nil {
				t.Errorf("a tenant may %s", name)
			}
		}
		// What migration tools need beyond reading and writing.
		if err := s.db.CreateCollection(t.Context(), "c"); err != nil {
			t.Error(err)
		}
		if _, err := s.db.Collection("c").Indexes().CreateOne(t.Context(), mongo.IndexModel{Keys: bson.D{{Key: "a", Value: 1}}}); err != nil {
			t.Error(err)
		}
	})
}

func databaseOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return strings.TrimPrefix(u.Path, "/")
}
