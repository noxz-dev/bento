package sim

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"bento/internal/core"
)

// Kind names what a step does. The comments say which fields it reads.
type Kind string

const (
	// People on the Git host. N picks a pull request, counted in the order of opening.
	Open       Kind = "open"       // Who, Repo, Branch, Name (tag), Alt (migration), Build, Flag (draft)
	Retitle    Kind = "retitle"    // N, Name (tag)
	Push       Kind = "push"       // N, Alt (migration), Build, Flag (the commit does not work)
	Rebase     Kind = "rebase"     // N, Build
	Merge      Kind = "merge"      // N, Flag (squash), Build (of main)
	Abandon    Kind = "abandon"    // N
	Reactivate Kind = "reactivate" // N
	Comment    Kind = "comment"    // N, Who (Alt 0: the author), Name (text)
	MainMoves  Kind = "main"       // Repo, Alt (migration), Build

	// People and agents on the API. Name is the environment.
	Create   Kind = "create"   // Who, Name, Flag (join), Alt (odd: with the branch of pull request N), Branch (ownServer: a database server of its own)
	Override Kind = "override" // Who, Name, Repo, N (which commit), Flag (remove it again)
	Rollback Kind = "rollback" // Who, Name, N (revision)
	Stop     Kind = "stop"     // Who, Name
	Start    Kind = "start"    // Who, Name
	Reset    Kind = "reset"    // Who, Name, Flag (without confirmation)
	Save     Kind = "save"     // Who, Name, N (which saved data)
	Load     Kind = "load"     // Who, Name, N (which saved data), Flag (into a new environment)
	Discard  Kind = "discard"  // Who, N (which saved data)
	Extend   Kind = "extend"   // Who, Name, D
	Destroy  Kind = "destroy"  // Who, Name, Flag (without confirmation)
	Redeploy Kind = "redeploy" // Who, Name
	Refresh  Kind = "refresh"  // Who, Name
	RunJob   Kind = "job"      // Who, Name
	Join     Kind = "join"     // Who, Name, N
	Choose   Kind = "choose"   // Who, Name, Flag (join), Alt (even: no name), pull requests N and N+Alt
	Leave    Kind = "leave"    // Who, Name, N
	Move     Kind = "move"     // Who, Name, N (host, 0: any)
	Drain    Kind = "drain"    // Name (host), Flag (end it)
	AddHost  Kind = "add-host" // N (GiB)

	// Faults. D is how long they last unless a settle step ends them sooner.
	Crash        Kind = "crash"         // N (the control process dies at that many changes from now), D (time down)
	Restart      Kind = "restart"       // D (time down)
	Restore      Kind = "restore"       // D (age of the snapshot)
	Wipe         Kind = "wipe"          // the store is lost
	CutRunner    Kind = "cut-runner"    // Name (host), D
	LoseReply    Kind = "lose-reply"    // Name (host), N (calls)
	Duplicate    Kind = "duplicate"     // Name (host), N (calls)
	Delay        Kind = "delay"         // Name (host), D (per call), N (seconds it lasts)
	StaleState   Kind = "stale-state"   // Name (host), D (until the reconnect)
	GitDown      Kind = "git-down"      // D
	RejectToken  Kind = "reject-token"  // D
	GitStale     Kind = "git-stale"     // D
	RegistryDown Kind = "registry-down" // D
	ServerDown   Kind = "server-down"   // Name (server), D
	ServerFail   Kind = "server-fail"   // Name (server), Alt (operation), N (steps that still work)
	SlowStart    Kind = "slow-start"    // Name (host), D (per container), N (seconds it lasts)
	CrashLoop    Kind = "crash-loop"    // Name (environment), Alt (service), D
	Kill         Kind = "kill"          // Name (environment), Alt (service)
	FailJob      Kind = "fail-job"      // Alt (job), N (runs)
	SlowJob      Kind = "slow-job"      // Alt (job), D (per run), N (seconds it lasts)
	LoseHost     Kind = "lose-host"     // Name (host)
	BlobsDown    Kind = "blobs-down"    // D
	Heat         Kind = "heat"          // Name (host), D (its CPU is busy)

	// Settle ends all faults, waits until the system is idle and checks everything.
	Settle Kind = "settle"
)

// Build is what the pipeline does with a new commit.
type Build string

const (
	BuildOK      Build = "ok"      // images after 20 seconds, then a hint
	BuildLate    Build = "late"    // images after several minutes
	BuildFailed  Build = "failed"  // no image, and the pipeline says so
	BuildNever   Build = "never"   // no image, no word
	BuildPartial Build = "partial" // one component of the repository gets no image
	BuildQuiet   Build = "quiet"   // images, but the hint is lost
)

// Step is one event of a scenario. A step whose target does not exist does
// nothing, so every subset of a scenario is a scenario.
type Step struct {
	Gap    time.Duration // time that passes before it
	Kind   Kind
	Who    int
	Repo   core.RepoName
	Branch string
	Name   string
	N      int
	Alt    int
	D      time.Duration
	Flag   bool
	Build  Build
}

func (st Step) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "+%s %s", st.Gap, st.Kind)
	add := func(name string, v any) { fmt.Fprintf(&b, " %s=%v", name, v) }
	switch st.Kind {
	case Open, Comment, Create, Override, Rollback, Stop, Start, Reset, Save, Load, Discard, Extend, Destroy, Redeploy, Refresh, RunJob, Join, Choose, Leave, Move:
		add("who", actorName(st.Who))
	}
	if st.Repo != "" {
		add("repo", st.Repo)
	}
	if st.Branch != "" {
		add("branch", st.Branch)
	}
	if st.Name != "" {
		add("name", fmt.Sprintf("%q", st.Name))
	}
	if st.N != 0 {
		add("n", st.N)
	}
	if st.Alt != 0 {
		add("alt", st.Alt)
	}
	if st.D != 0 {
		add("d", st.D)
	}
	if st.Flag {
		add("flag", true)
	}
	if st.Build != "" && st.Build != BuildOK {
		add("build", st.Build)
	}
	return b.String()
}

// Actors by number: the people, then the agent, the stranger and the admin.
const (
	whoBot   = 3
	whoDora  = 4
	whoAdmin = 5
)

func actor(n int) core.Identity {
	switch {
	case n < len(people):
		return people[n].id
	case n == whoBot:
		return bot
	case n == whoDora:
		return dora.id
	}
	return root
}

func actorName(n int) string {
	if a := actor(n); a.Name != "" {
		return a.Name
	}
	return actor(n).ID
}

// ownServer as the branch of a create step asks for a database server inside the
// environment.
const ownServer = "own-server"

// maxHosts is how many hosts a run gets. AddHost does nothing beyond it.
const maxHosts = 4

var (
	envNames = []string{"alpha", "beta", "gamma", "delta", "omega"}
	branches = []string{"feature/login", "bugfix/login", "feature/search", "feature/pay", "fix/a-very-long-branch-name-that-has-to-be-cut"}
	servers  = []string{"postgres", "rabbitmq"}
	services = []string{"api", "worker", "web", core.GateService}
	jobs     = []string{"migrator", "bootstrap", "seed", "e2e"}
	comments = []string{"/bento up", "/bento join alpha", "/bento join beta", "/bento leave", "/bento redeploy", "/bento status", "/bento destroy", "Looks good to me"}
)

type weighted struct {
	kind   Kind
	weight float64
}

var actions = []weighted{
	{Open, 10}, {Retitle, 6}, {Push, 10}, {Rebase, 2}, {Merge, 5}, {Abandon, 2}, {Reactivate, 1}, {Comment, 5}, {MainMoves, 4},
	{Create, 4}, {Override, 3}, {Rollback, 3}, {Stop, 3}, {Start, 3}, {Reset, 2}, {Save, 2}, {Load, 2}, {Discard, 0.7}, {Extend, 1}, {Destroy, 3}, {Redeploy, 2},
	{Refresh, 2}, {RunJob, 2}, {Join, 1}, {Choose, 3}, {Leave, 1.5}, {Move, 5}, {Drain, 1}, {AddHost, 0.5},
}

var faults = []weighted{
	{Crash, 6}, {Restart, 1.5}, {Restore, 1}, {Wipe, 0.3}, {CutRunner, 3}, {LoseReply, 2}, {Duplicate, 2}, {Delay, 2},
	{StaleState, 1}, {GitDown, 2}, {RejectToken, 1}, {GitStale, 1}, {RegistryDown, 2}, {ServerDown, 2}, {ServerFail, 2},
	{SlowStart, 1}, {CrashLoop, 2}, {Kill, 2}, {FailJob, 2}, {SlowJob, 1}, {LoseHost, 0.5}, {BlobsDown, 1}, {Heat, 4},
}

func pick(r *rand.Rand, from []weighted) Kind {
	total := 0.0
	for _, w := range from {
		total += w.weight
	}
	x := r.Float64() * total
	for _, w := range from {
		if x -= w.weight; x < 0 {
			return w.kind
		}
	}
	return from[len(from)-1].kind
}

func oneOf[T any](r *rand.Rand, from []T) T { return from[r.IntN(len(from))] }

func between(r *rand.Rand, low, high time.Duration) time.Duration {
	return low + time.Duration(r.Int64N(int64(high-low)/int64(time.Second)+1))*time.Second
}

// Generate makes the scenario of a seed. It reads nothing but the seed.
func Generate(seed uint64) []Step {
	r := rand.New(rand.NewPCG(seed, 0x62656e746f))
	// Some runs are calm, some are mostly faults.
	faulty := []float64{0, 0.15, 0.3, 0.5}[r.IntN(4)]
	length := 25 + r.IntN(40)
	var steps []Step
	hosts := 2
	if r.IntN(2) == 0 { // room to move in
		steps = append(steps, Step{Gap: gap(r), Kind: AddHost, N: 8})
		hosts++
	}
	var made []string // names that may exist by now
	for i := 0; len(steps) < length; i++ {
		st := Step{Gap: gap(r)}
		switch {
		case i < 3:
			st.Kind = Open
		case i%14 == 13:
			st.Kind = Settle
		case r.Float64() < faulty:
			st.Kind = pick(r, faults)
		default:
			st.Kind = pick(r, actions)
		}
		st.Who = r.IntN(len(people))
		if r.IntN(8) == 0 {
			st.Who = whoBot + r.IntN(3)
		}
		st.N = r.IntN(12)
		st.Alt = r.IntN(6)
		st.Name = oneOf(r, envNames)
		host := fmt.Sprintf("h%d", 1+r.IntN(hosts))
		switch st.Kind {
		case Open:
			st.Who, st.Repo, st.Branch, st.Build, st.N = r.IntN(len(people)), oneOf(r, repos), oneOf(r, branches), build(r), 0
			switch x := r.IntN(10); {
			case x < 6:
				made = append(made, st.Name)
				st.Name = "[env:" + st.Name + "]"
			case x < 8:
				st.Name = "[env]"
			case x < 9:
				st.Name = "[ENV: Not A Name ]"
			default:
				st.Name = ""
			}
			st.Flag = r.IntN(5) == 0
		case Retitle:
			st.Who, st.Alt = 0, 0
			switch x := r.IntN(6); {
			case x < 3:
				st.Name = "[env:" + st.Name + "]"
			case x < 4:
				st.Name = "[env]"
			default:
				st.Name = ""
			}
		case Push:
			st.Who, st.Name, st.Build, st.Flag = 0, "", build(r), r.IntN(8) == 0
		case Rebase:
			st.Who, st.Name, st.Alt, st.Build = 0, "", 0, build(r)
		case Merge:
			st.Who, st.Name, st.Alt, st.Build, st.Flag = 0, "", 0, build(r), r.IntN(2) == 0
		case Abandon, Reactivate:
			st.Who, st.Name, st.Alt = 0, "", 0
		case Comment:
			st.Name = oneOf(r, comments)
			if st.Alt = r.IntN(4); st.Alt > 1 {
				st.Alt = 0
			}
		case MainMoves:
			st.Who, st.Name, st.N, st.Repo, st.Build = 0, "", 0, oneOf(r, repos), build(r)
		case Create:
			st.Flag = r.IntN(3) == 0
			switch x := r.IntN(12); {
			case x == 0:
				st.Name = core.MainEnvName
			case x == 1:
				st.Name = "Not_A_Name"
			case x == 2:
				st.Name = ""
			case x < 6:
				st.Name = oneOf(r, []string{"scratch", "trial"})
			}
			if r.IntN(2) == 0 {
				st.Branch, st.Name = ownServer, oneOf(r, []string{"scratch", "trial"})
			}
			made = append(made, st.Name)
		case Override:
			st.Repo, st.Flag = oneOf(r, repos), r.IntN(5) == 0
		case Rollback:
			st.Alt = 0
		case Stop, Start, Redeploy, Refresh, RunJob:
			st.N, st.Alt = 0, 0
		case Reset, Destroy:
			st.N, st.Alt, st.Flag = 0, 0, r.IntN(6) == 0
		case Save, Load:
			st.Name = aimed(r, made, st.Name)
			st.N, st.Alt, st.Flag = r.IntN(3), 0, st.Kind == Load && r.IntN(3) == 0
		case Discard:
			st.N, st.Alt, st.Name = r.IntN(3), 0, ""
		case Extend:
			st.N, st.Alt, st.D = 0, 0, between(r, time.Hour, 20*time.Hour)
		case Join, Leave:
			st.Alt = 0
		case Choose:
			st.Flag = r.IntN(3) > 0
		case Move:
			st.Name = aimed(r, made, st.Name)
			st.N, st.Alt = r.IntN(hosts+1), 0
		case Drain:
			st.Who, st.N, st.Alt, st.Name, st.Flag = 0, 0, 0, host, r.IntN(2) == 0
		case AddHost:
			st.Who, st.Alt, st.Name, st.N = 0, 0, "", 2+r.IntN(2)
			hosts = min(hosts+1, maxHosts)
		case Crash:
			st.Who, st.Alt, st.Name, st.N, st.D = 0, 0, "", 1+r.IntN(40), between(r, 5*time.Second, 2*time.Minute)
		case Restart:
			st.Who, st.Alt, st.Name, st.N, st.D = 0, 0, "", 0, between(r, 5*time.Second, 4*time.Minute)
		case Restore:
			st.Who, st.Alt, st.Name, st.N, st.D = 0, 0, "", 0, between(r, 10*time.Second, 5*time.Minute)
		case Wipe, Settle:
			st.Who, st.Alt, st.Name, st.N = 0, 0, "", 0
		case CutRunner:
			st.Who, st.Alt, st.N, st.Name, st.D = 0, 0, 0, host, between(r, 10*time.Second, 7*time.Minute)
		case LoseReply, Duplicate:
			st.Who, st.Alt, st.Name, st.N = 0, 0, host, 1+r.IntN(3)
		case Delay:
			st.Who, st.Alt, st.Name, st.D, st.N = 0, 0, host, between(r, time.Second, 20*time.Second), 30+r.IntN(300)
		case StaleState:
			st.Who, st.Alt, st.N, st.Name, st.D = 0, 0, 0, host, between(r, 5*time.Second, time.Minute)
		case GitDown, RejectToken, GitStale, RegistryDown, BlobsDown:
			st.Who, st.Alt, st.N, st.Name, st.D = 0, 0, 0, "", between(r, 30*time.Second, 8*time.Minute)
		case ServerDown:
			st.Who, st.Alt, st.N, st.Name, st.D = 0, 0, 0, oneOf(r, servers), between(r, 20*time.Second, 6*time.Minute)
		case ServerFail:
			st.Who, st.Name, st.Alt, st.N = 0, oneOf(r, servers), r.IntN(5), r.IntN(4)
		case SlowStart:
			st.Who, st.Alt, st.Name, st.D, st.N = 0, 0, host, between(r, 10*time.Second, 90*time.Second), 60+r.IntN(300)
		case CrashLoop:
			st.Who, st.N, st.Alt, st.D = 0, 0, r.IntN(len(services)), between(r, 20*time.Second, 5*time.Minute)
		case Kill:
			st.Who, st.N, st.Alt = 0, 0, r.IntN(len(services))
		case FailJob:
			st.Who, st.Name, st.Alt, st.N = 0, "", r.IntN(len(jobs)), 1+r.IntN(6)
		case SlowJob:
			st.Who, st.Name, st.Alt, st.D, st.N = 0, "", r.IntN(len(jobs)), between(r, 30*time.Second, 3*time.Minute), 60+r.IntN(300)
		case Heat:
			st.Who, st.Alt, st.N, st.Name, st.D = 0, 0, 0, host, between(r, 5*time.Minute, 25*time.Minute)
		case LoseHost:
			st.Who, st.N, st.Alt, st.Name = 0, 0, 0, host
		}
		steps = append(steps, st)
		if st.Branch == ownServer { // its volume only matters when it goes somewhere
			for range 1 + r.IntN(3) {
				next := Step{Gap: between(r, time.Minute, 4*time.Minute), Kind: oneOf(r, []Kind{Move, Save, Load, Crash}), Who: st.Who, Name: st.Name, N: r.IntN(3)}
				if next.Kind == Crash {
					next.Who, next.Name, next.N, next.D = 0, "", 1+r.IntN(40), between(r, 5*time.Second, 2*time.Minute)
				}
				steps = append(steps, next)
			}
		}
	}
	return steps
}

// aimed picks a name that an earlier step used, because a step without a target
// does nothing.
func aimed(r *rand.Rand, made []string, other string) string {
	if len(made) == 0 {
		return other
	}
	return oneOf(r, made)
}

func gap(r *rand.Rand) time.Duration {
	switch x := r.IntN(10); {
	case x < 6:
		return between(r, time.Second, 20*time.Second)
	case x < 9:
		return between(r, 20*time.Second, 2*time.Minute)
	}
	return between(r, 2*time.Minute, 8*time.Minute)
}

func build(r *rand.Rand) Build {
	switch x := r.IntN(20); {
	case x < 13:
		return BuildOK
	case x < 15:
		return BuildLate
	case x < 16:
		return BuildFailed
	case x < 17:
		return BuildNever
	case x < 18:
		return BuildPartial
	}
	return BuildQuiet
}
