// Command forge manages a Forge installation from a terminal, through the admin API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

var (
	version   = "dev"
	commit    = "unknown"
	buildTime = "unknown"
)

const usage = `Usage: forge COMMAND [ARGUMENTS]

  apps                          list the apps
  deployments [APP]             list recent deployments
  workers                       list the workers that are online
  deploy OWNER/REPO             deploy the newest commit and wait until it runs
      --branch NAME             branch, main by default
      --commit SHA              another commit
      --detach                  do not wait
  logs APP|ID [-f]              show the output, and follow it with -f
  stop APP|ID                   stop an app or one deployment
  retry APP|ID                  try a failed or stopped deployment again
  rollback ID                   deploy the commit of an earlier deployment and wait
      --detach                  do not wait
  data APP                      show where the persistent data of an app is
  data forget APP               let the next version start with empty data on any worker
  domains APP                   list the additional domains of an app
  domains add APP DOMAIN        lead a domain to an app
  domains rm APP DOMAIN         take a domain away from an app
  secrets APP                   list the names of the secrets
  secrets set APP KEY           store a secret, read from standard input
      --repo OWNER/REPO         needed before the first deployment
  secrets rm APP KEY            delete a secret
  repos                         list the allowed repositories
  repos add OWNER/REPO          allow a repository
  repos rm OWNER/REPO           remove a repository
  webhook-secret OWNER/REPO     show the secret for the GitHub webhook
  version                       show the version

FORGE_URL is the address of the control plane. The admin token comes from FORGE_ADMIN_TOKEN or from the file named by FORGE_ADMIN_TOKEN_FILE.
`

// errUsage reports wrong arguments.
var errUsage = errors.New("wrong arguments, see: forge help")

// pollInterval is how often new output is requested.
var pollInterval = time.Second

type command struct {
	api *client
	in  io.Reader
	out io.Writer
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdin, os.Stdout)
	if err == nil {
		return
	}
	stop()
	fmt.Fprintln(os.Stderr, "forge: "+printable(err.Error()))
	if errors.Is(err, errUsage) {
		os.Exit(2)
	}
	os.Exit(1)
}

func run(ctx context.Context, args []string, getenv func(string) string, in io.Reader, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		_, err := io.WriteString(out, usage)
		return err
	case "version", "--version":
		_, err := fmt.Fprintf(out, "forge %s (commit %s, built %s)\n", version, commit, buildTime)
		return err
	}
	commands := map[string]func(*command, context.Context, []string) error{
		"apps": (*command).apps, "deployments": (*command).deployments, "workers": (*command).workers, "deploy": (*command).deploy,
		"logs": (*command).logs, "stop": (*command).stop, "retry": (*command).retry, "rollback": (*command).rollback,
		"secrets": (*command).secrets, "data": (*command).data, "domains": (*command).domains, "repos": (*command).repos, "webhook-secret": (*command).webhookSecret,
	}
	execute, ok := commands[args[0]]
	if !ok {
		return errUsage
	}
	api, err := newClient(getenv)
	if err != nil {
		return err
	}
	err = execute(&command{api: api, in: in, out: out}, ctx, args[1:])
	if ctx.Err() != nil {
		return errors.New("interrupted")
	}
	return err
}

// parse reads flags before and after the arguments and checks the number of arguments.
func parse(flags *flag.FlagSet, args []string, least int, most int) ([]string, error) {
	flags.SetOutput(io.Discard)
	var plain []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, errUsage
		}
		if flags.NArg() == 0 {
			break
		}
		plain = append(plain, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if len(plain) < least || len(plain) > most {
		return nil, errUsage
	}
	return plain, nil
}

func noFlags() *flag.FlagSet {
	return flag.NewFlagSet("", flag.ContinueOnError)
}

// table prints rows in columns.
func (c *command) table(rows [][]string) error {
	writer := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		for i := range row {
			row[i] = strings.ReplaceAll(printable(row[i]), "\n", " ")
		}
		_, _ = fmt.Fprintln(writer, strings.Join(row, "\t"))
	}
	return writer.Flush()
}

func (c *command) say(format string, values ...any) {
	_, _ = fmt.Fprintln(c.out, printable(fmt.Sprintf(format, values...)))
}

func short(sha string) string {
	return sha[:min(len(sha), 7)]
}

func (c *command) apps(ctx context.Context, args []string) error {
	if _, err := parse(noFlags(), args, 0, 0); err != nil {
		return err
	}
	apps, err := c.api.apps(ctx)
	if err != nil {
		return err
	}
	rows := [][]string{{"APP", "STATUS", "HEALTH", "WORKER", "COMMIT", "HOST"}}
	for _, app := range apps {
		status := app.Status
		if app.ActiveID != 0 && app.ActiveID != app.ID {
			status += fmt.Sprintf(" (%d is %s)", app.ActiveID, app.ActiveStatus)
		}
		rows = append(rows, []string{app.App, status, app.Health, app.Worker, short(app.Commit), app.Host})
	}
	return c.table(rows)
}

func (c *command) deployments(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 0, 1)
	if err != nil {
		return err
	}
	var found []deployment
	if err := c.api.call(ctx, "GET", "/api/v1/deployments", nil, &found); err != nil {
		return err
	}
	rows := [][]string{{"ID", "APP", "STATUS", "COMMIT", "BRANCH", "WORKER", "CREATED"}}
	for _, item := range found {
		if len(args) == 0 || args[0] == item.App {
			rows = append(rows, []string{strconv.FormatInt(item.ID, 10), item.App, item.Status, short(item.Commit), item.Branch, item.Worker, item.Created.Local().Format("2006-01-02 15:04")})
		}
	}
	return c.table(rows)
}

func (c *command) workers(ctx context.Context, args []string) error {
	if _, err := parse(noFlags(), args, 0, 0); err != nil {
		return err
	}
	var workers []struct {
		ID       string  `json:"id"`
		Address  string  `json:"address"`
		CPU      float64 `json:"cpu_capacity"`
		CPUUsed  float64 `json:"cpu_used"`
		Memory   int64   `json:"memory_capacity"`
		MemoryIn int64   `json:"memory_used"`
	}
	if err := c.api.call(ctx, "GET", "/api/v1/agents", nil, &workers); err != nil {
		return err
	}
	rows := [][]string{{"WORKER", "ADDRESS", "CPU", "MEMORY"}}
	for _, worker := range workers {
		rows = append(rows, []string{worker.ID, worker.Address, fmt.Sprintf("%.1f of %.1f", worker.CPUUsed, worker.CPU), fmt.Sprintf("%d of %d MiB", worker.MemoryIn>>20, worker.Memory>>20)})
	}
	return c.table(rows)
}

func (c *command) deploy(ctx context.Context, args []string) error {
	flags := noFlags()
	branch, sha := flags.String("branch", "main", ""), flags.String("commit", "", "")
	detach := flags.Bool("detach", false, "")
	args, err := parse(flags, args, 1, 1)
	if err != nil {
		return err
	}
	var created deployment
	if err := c.api.call(ctx, "POST", "/api/v1/deployments", map[string]string{"repo": args[0], "branch": *branch, "commit_sha": *sha}, &created); err != nil {
		return err
	}
	return c.created(ctx, created, *detach)
}

func (c *command) rollback(ctx context.Context, args []string) error {
	flags := noFlags()
	detach := flags.Bool("detach", false, "")
	args, err := parse(flags, args, 1, 1)
	if err != nil {
		return err
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		return errors.New("rollback needs the ID of a deployment, see: forge deployments APP")
	}
	var created deployment
	if err := c.api.call(ctx, "POST", fmt.Sprintf("/api/v1/deployments/%d/rollback", id), nil, &created); err != nil {
		return err
	}
	return c.created(ctx, created, *detach)
}

// created reports a new deployment and, unless detached, shows its output until it runs or fails.
func (c *command) created(ctx context.Context, created deployment, detach bool) error {
	c.say("deployment %d of %s at %s", created.ID, created.App, short(created.Commit))
	if detach {
		return nil
	}
	shown := ""
	return c.follow(ctx, created.ID, func(current deployment) (bool, error) {
		switch current.Status {
		case "pending":
			if current.HealthReason != shown {
				shown = current.HealthReason
				c.say("%s", shown)
			}
		case "running":
			c.say("%s is running at %s", current.App, current.Host)
			return true, nil
		case "failed", "stopping", "stopped":
			if current.HealthReason != "" {
				return true, fmt.Errorf("deployment %d is %s: %s", current.ID, current.Status, current.HealthReason)
			}
			return true, fmt.Errorf("deployment %d is %s", current.ID, current.Status)
		}
		return false, nil
	})
}

func (c *command) logs(ctx context.Context, args []string) error {
	flags := noFlags()
	follow := flags.Bool("f", false, "")
	args, err := parse(flags, args, 1, 1)
	if err != nil {
		return err
	}
	target, err := c.newest(ctx, args[0])
	if err != nil {
		return err
	}
	if !*follow {
		return (&output{command: c, deployment: target}).show(ctx)
	}
	return c.follow(ctx, target, func(current deployment) (bool, error) { return current.Status == "stopped", nil })
}

// follow shows new output until done says so. The state is read before the output, so nothing written earlier is missed.
func (c *command) follow(ctx context.Context, id int64, done func(deployment) (bool, error)) error {
	log := &output{command: c, deployment: id}
	for {
		current, err := c.api.deployment(ctx, id)
		if err != nil {
			return err
		}
		if err := log.show(ctx); err != nil {
			return err
		}
		if ended, err := done(current); ended {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// newest returns the ID in an argument, or the newest deployment of the app it names.
func (c *command) newest(ctx context.Context, argument string) (int64, error) {
	if id, err := strconv.ParseInt(argument, 10, 64); err == nil {
		return id, nil
	}
	app, err := c.app(ctx, argument)
	return app.ID, err
}

func (c *command) app(ctx context.Context, name string) (deployment, error) {
	apps, err := c.api.apps(ctx)
	if err != nil {
		return deployment{}, err
	}
	for _, app := range apps {
		if app.App == name {
			return app, nil
		}
	}
	return deployment{}, fmt.Errorf("there is no app %s", name)
}

func (c *command) stop(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 1, 1)
	if err != nil {
		return err
	}
	var targets []int64
	if id, err := strconv.ParseInt(args[0], 10, 64); err == nil {
		targets = []int64{id}
	} else {
		app, err := c.app(ctx, args[0])
		if err != nil {
			return err
		}
		// An older version may still serve while the newest one is built or has failed. The newest stops first, so that it cannot take over.
		targets = []int64{app.ID}
		if app.ActiveID != 0 && app.ActiveID != app.ID {
			targets = append(targets, app.ActiveID)
		}
	}
	for _, id := range targets {
		var answer struct {
			Status string `json:"status"`
		}
		if err := c.api.call(ctx, "DELETE", fmt.Sprintf("/api/v1/deployments/%d", id), nil, &answer); err != nil {
			return err
		}
		c.say("deployment %d is %s", id, answer.Status)
	}
	return nil
}

func (c *command) retry(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 1, 1)
	if err != nil {
		return err
	}
	id, err := c.newest(ctx, args[0])
	if err != nil {
		return err
	}
	if err := c.api.call(ctx, "POST", fmt.Sprintf("/api/v1/deployments/%d/retry", id), nil, nil); err != nil {
		return err
	}
	c.say("deployment %d is queued", id)
	return nil
}

func (c *command) secrets(ctx context.Context, args []string) error {
	flags := noFlags()
	repo := flags.String("repo", "", "")
	args, err := parse(flags, args, 1, 3)
	if err != nil {
		return err
	}
	path := func(app string) string { return "/api/v1/apps/" + url.PathEscape(app) + "/secrets" }
	switch {
	case len(args) == 1:
		var found struct {
			Keys []string `json:"keys"`
		}
		if err := c.api.call(ctx, "GET", path(args[0]), nil, &found); err != nil {
			return err
		}
		for _, key := range found.Keys {
			c.say("%s", key)
		}
		return nil
	case len(args) == 3 && args[0] == "set":
		// Not an argument, because other users can read those and shells remember them.
		value, err := io.ReadAll(c.in)
		if err != nil {
			return err
		}
		text := strings.TrimSuffix(strings.TrimSuffix(string(value), "\n"), "\r")
		if text == "" {
			return errors.New("the secret on standard input is empty")
		}
		if err := c.api.call(ctx, "PUT", path(args[1])+"/"+url.PathEscape(args[2]), map[string]string{"value": text, "repo": *repo}, nil); err != nil {
			return err
		}
		c.say("%s is stored; the next deployment of %s uses it", args[2], args[1])
		return nil
	case len(args) == 3 && args[0] == "rm":
		if err := c.api.call(ctx, "DELETE", path(args[1])+"/"+url.PathEscape(args[2]), nil, nil); err != nil {
			return err
		}
		c.say("%s is deleted", args[2])
		return nil
	}
	return errUsage
}

func (c *command) data(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 1, 2)
	if err != nil {
		return err
	}
	method, app := "GET", args[0]
	if len(args) == 2 {
		if args[0] != "forget" {
			return errUsage
		}
		method, app = "DELETE", args[1]
	}
	var data struct {
		Worker    string `json:"worker"`
		Directory string `json:"directory"`
	}
	if err := c.api.call(ctx, method, "/api/v1/apps/"+url.PathEscape(app)+"/data", nil, &data); err != nil {
		return err
	}
	if method == "DELETE" {
		c.say("the next version of %s starts with empty data; the old files are still in /var/lib/forge-data/%s on %s", app, data.Directory, data.Worker)
	} else {
		c.say("/var/lib/forge-data/%s on %s", data.Directory, data.Worker)
	}
	return nil
}

func (c *command) domains(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 1, 3)
	if err != nil {
		return err
	}
	path := func(app string) string { return "/api/v1/apps/" + url.PathEscape(app) + "/domains" }
	switch {
	case len(args) == 1:
		var found struct {
			Domains []string `json:"domains"`
		}
		if err := c.api.call(ctx, "GET", path(args[0]), nil, &found); err != nil {
			return err
		}
		for _, domain := range found.Domains {
			c.say("%s", domain)
		}
		return nil
	case len(args) == 3 && args[0] == "add":
		if err := c.api.call(ctx, "PUT", path(args[1])+"/"+url.PathEscape(args[2]), nil, nil); err != nil {
			return err
		}
		c.say("%s leads to %s once its DNS record points at the control plane", args[2], args[1])
		return nil
	case len(args) == 3 && args[0] == "rm":
		if err := c.api.call(ctx, "DELETE", path(args[1])+"/"+url.PathEscape(args[2]), nil, nil); err != nil {
			return err
		}
		c.say("%s no longer leads to %s", args[2], args[1])
		return nil
	}
	return errUsage
}

// repoPath returns the API path of a repository.
func repoPath(name string) (string, error) {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", fmt.Errorf("%s is not OWNER/REPO", name)
	}
	return "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo), nil
}

func (c *command) repos(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 0, 2)
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		var found struct {
			Repos []struct {
				Repo       string `json:"repo"`
				Source     string `json:"source"`
				Credential bool   `json:"has_credential"`
			} `json:"repos"`
		}
		if err := c.api.call(ctx, "GET", "/api/v1/repos", nil, &found); err != nil {
			return err
		}
		rows := [][]string{{"REPOSITORY", "SOURCE", "CREDENTIAL"}}
		for _, repo := range found.Repos {
			rows = append(rows, []string{repo.Repo, repo.Source, map[bool]string{true: "yes", false: "no"}[repo.Credential]})
		}
		return c.table(rows)
	case len(args) == 2 && args[0] == "add":
		if err := c.api.call(ctx, "POST", "/api/v1/repos", map[string]string{"repo": args[1]}, nil); err != nil {
			return err
		}
		c.say("%s is allowed", args[1])
		return nil
	case len(args) == 2 && args[0] == "rm":
		path, err := repoPath(args[1])
		if err != nil {
			return err
		}
		if err := c.api.call(ctx, "DELETE", path, nil, nil); err != nil {
			return err
		}
		c.say("%s is removed", args[1])
		return nil
	}
	return errUsage
}

func (c *command) webhookSecret(ctx context.Context, args []string) error {
	args, err := parse(noFlags(), args, 1, 1)
	if err != nil {
		return err
	}
	path, err := repoPath(args[0])
	if err != nil {
		return err
	}
	var found struct {
		Secret string `json:"secret"`
	}
	if err := c.api.call(ctx, "GET", path+"/webhook-secret", nil, &found); err != nil {
		return err
	}
	c.say("%s", found.Secret)
	return nil
}
