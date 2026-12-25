// Package mongodb manages one user and its databases per environment.
package mongodb

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"

	"bento/internal/core"
	"bento/internal/driver/internal/engine"
)

const codeUserNotFound = 11

// usersDB holds every tenant user, so one login works for all databases of an
// environment and survives their removal. The URLs name it as authSource.
const usersDB = "admin"

type driver struct {
	engine.Server
	connect func() (*mongo.Client, error)
	client  *mongo.Client // nil until connect was called
}

type dialer func(ctx context.Context, network, addr string) (net.Conn, error)

func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

func Open(s engine.Server) (core.Driver, error) {
	addr := s.Target.Addr(s.MainPort())
	opts := options.Client().
		SetAppName("bento").
		SetHosts([]string{addr}).
		SetDirect(true).
		SetDialer(dialer(s.Target.Dial)).
		SetServerSelectionTimeout(10 * time.Second)
	if s.Target.AdminUser != "" {
		opts.SetAuth(options.Credential{AuthSource: usersDB, Username: s.Target.AdminUser, Password: s.Target.AdminPass, PasswordSet: true})
	}
	tlsConfig, err := s.TLS(addr)
	if err != nil {
		return nil, err
	}
	if tlsConfig != nil {
		opts.SetTLSConfig(tlsConfig)
	}
	d := &driver{Server: s}
	// Not here, because mongo.Connect dials at once.
	d.connect = sync.OnceValues(func() (*mongo.Client, error) {
		client, err := mongo.Connect(opts)
		if err != nil {
			return nil, s.BadAddress(addr, err)
		}
		d.client = client
		return client, nil
	})
	return d, nil
}

func (d *driver) Close() error {
	if d.client == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return d.client.Disconnect(ctx)
}

func (d *driver) fail(err error, doing string) error {
	_, selection := errors.AsType[topology.ServerSelectionError](err)
	_, connection := errors.AsType[topology.ConnectionError](err)
	if selection || connection || mongo.IsNetworkError(err) {
		return d.Down(err)
	}
	return d.Fail(err, doing)
}

func (d *driver) users(ctx context.Context, command bson.D) error {
	client, err := d.connect()
	if err != nil {
		return err
	}
	return client.Database(usersDB).RunCommand(ctx, command).Err()
}

func (d *driver) Check(ctx context.Context) error {
	client, err := d.connect()
	if err != nil {
		return err
	}
	// Needs a login, unlike ping.
	if _, err := client.ListDatabaseNames(ctx, bson.D{}); err != nil {
		return d.Down(err)
	}
	return nil
}

func (d *driver) Create(ctx context.Context, t core.Tenant) error {
	return d.fail(d.create(ctx, t), "create the user")
}

// create does not create databases: MongoDB does that at the first write.
func (d *driver) create(ctx context.Context, t core.Tenant) error {
	names, err := d.Databases(t)
	if err != nil {
		return err
	}
	roles := bson.A{}
	for _, name := range names {
		// Not dbOwner, which could create further users.
		roles = append(roles, bson.D{{Key: "role", Value: "readWrite"}, {Key: "db", Value: name}},
			bson.D{{Key: "role", Value: "dbAdmin"}, {Key: "db", Value: name}})
	}
	user := func(command string) bson.D {
		return bson.D{{Key: command, Value: d.User(t.Env)}, {Key: "pwd", Value: t.Password}, {Key: "roles", Value: roles}}
	}
	err = d.users(ctx, user("updateUser"))
	if isUserNotFound(err) {
		err = d.users(ctx, user("createUser"))
	}
	return err
}

func (d *driver) Reset(ctx context.Context, t core.Tenant) error {
	if err := d.Remove(ctx, t.Env); err != nil {
		return err
	}
	return d.Create(ctx, t)
}

func (d *driver) Remove(ctx context.Context, env core.EnvID) error {
	client, err := d.connect()
	if err != nil {
		return err
	}
	// The user goes first. A write that is still running would bring its database back.
	if err := d.dropUser(ctx, env); err != nil {
		return d.fail(err, "remove the user")
	}
	names, err := client.ListDatabaseNames(ctx, bson.D{})
	if err != nil {
		return d.fail(err, "list the databases")
	}
	for _, name := range names {
		if !d.Owns(env, name) {
			continue
		}
		if err := client.Database(name).Drop(ctx); err != nil {
			return d.fail(err, "drop the databases")
		}
	}
	return nil
}

func (d *driver) Rotate(ctx context.Context, t core.Tenant) error {
	// MongoDB keeps a connection logged in after a password change. It logs out
	// the connections of a user that was dropped, even if the name comes back.
	if err := d.dropUser(ctx, t.Env); err != nil {
		return d.fail(err, "rotate the credentials")
	}
	return d.Create(ctx, t)
}

func (d *driver) dropUser(ctx context.Context, env core.EnvID) error {
	name := d.User(env)
	if err := d.users(ctx, bson.D{{Key: "dropUser", Value: name}}); err != nil && !isUserNotFound(err) {
		return err
	}
	return d.users(ctx, bson.D{{Key: "killAllSessions", Value: bson.A{bson.D{{Key: "user", Value: name}, {Key: "db", Value: usersDB}}}}})
}

func (d *driver) List(ctx context.Context) ([]core.Tenancy, error) {
	client, err := d.connect()
	if err != nil {
		return nil, err
	}
	var out []core.Tenancy
	add := func(name string, size int64) {
		if t, ok := d.Tenancy(name, size); ok {
			out = append(out, t)
		}
	}
	databases, err := client.ListDatabases(ctx, bson.D{})
	if err != nil {
		return nil, d.fail(err, "list the databases")
	}
	for _, db := range databases.Databases {
		add(db.Name, db.SizeOnDisk)
	}
	var users struct {
		Users []struct {
			User string `bson:"user"`
		} `bson:"users"`
	}
	if err := client.Database(usersDB).RunCommand(ctx, bson.D{{Key: "usersInfo", Value: 1}}).Decode(&users); err != nil {
		return nil, d.fail(err, "list the users")
	}
	for _, u := range users.Users {
		add(u.User, 0)
	}
	return out, nil
}

func isUserNotFound(err error) bool {
	e, ok := errors.AsType[mongo.CommandError](err)
	return ok && e.Code == codeUserNotFound
}
