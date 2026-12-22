package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/iamaaasif/ItWorkedOnStaging/internal/wire"
)

// Only these services can be seen or restarted. The panel can't widen the list.
var managed = regexp.MustCompile(`^(nginx|apache2|lsws|lshttpd|php[0-9.]*-fpm|mariadb|mysql|redis-server|valkey-server|postgresql(@[0-9]+-main)?|fail2ban|postfix(@-)?|dovecot|rspamd|cron|iwos-[a-z0-9-]+@[0-9]+)\.service$`)

func services(ctx context.Context) ([]wire.Service, error) {
	out, err := run(ctx, "systemctl", "list-units", "--type=service", "--all", "--plain", "--no-legend", "--no-pager")
	if err != nil {
		return nil, err
	}
	list := []wire.Service{}
	for l := range strings.Lines(out) {
		f := strings.Fields(l)
		if len(f) < 4 || f[1] != "loaded" || !managed.MatchString(f[0]) {
			continue
		}
		p, err := show(ctx, f[0], "Description", "ActiveState", "SubState", "MemoryCurrent", "ActiveEnterTimestamp")
		if err != nil {
			return nil, err
		}
		s := wire.Service{Name: f[0], Desc: p["Description"], Active: p["ActiveState"], Sub: p["SubState"], Since: p["ActiveEnterTimestamp"], Memory: memory(p)}
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

func memory(p map[string]string) uint64 {
	n, err := strconv.ParseUint(p["MemoryCurrent"], 10, 64)
	if err != nil || n == 1<<64-1 { // "not set"
		return 0
	}
	return n
}

func show(ctx context.Context, unit string, props ...string) (map[string]string, error) {
	out, err := run(ctx, "systemctl", "show", "--no-pager", "-p", strings.Join(props, ","), "--", unit)
	if err != nil {
		return nil, err
	}
	m := map[string]string{}
	for l := range strings.Lines(out) {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			m[k] = v
		}
	}
	return m, nil
}

func serviceAction(ctx context.Context, a wire.ServiceAction) error {
	if !managed.MatchString(a.Name) {
		return fmt.Errorf("%s is not a service this agent manages", a.Name)
	}
	if a.Action != "restart" && a.Action != "reload" {
		return errors.New("only restart and reload are allowed")
	}
	if a.Name == "nginx.service" { // never take a working web server down for a bad config
		if _, err := run(ctx, "nginx", "-t"); err != nil {
			return fmt.Errorf("nginx config has an error, so nothing was changed: %w", err)
		}
	}
	_, err := run(ctx, "systemctl", a.Action, "--", a.Name)
	return err
}
