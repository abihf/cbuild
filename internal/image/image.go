// Package image assembles the runtime filesystem and OCI image configuration.
package image

import (
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/abihf/cbuild/internal/spec"
	"github.com/moby/buildkit/client/llb"
)

// Config is the OCI runtime configuration emitted with the assembled rootfs.
type Config struct {
	User         string
	Env          []string
	WorkingDir   string
	Entrypoint   []string
	Cmd          []string
	ExposedPorts map[string]struct{}
}

// Assemble copies declared build outputs and adds runtime paths and accounts.
// results maps build names from spec.Contents.Builds to their final states.
// bootstrap must provide a trusted Alpine /bin/sh and is never copied to root.
func Assemble(root llb.State, results map[string]llb.State, s *spec.Spec, bootstrap llb.State) (llb.State, Config, error) {
	if s == nil {
		return root, Config{}, fmt.Errorf("nil image spec")
	}
	// Validate here as callers may construct a Spec directly rather than Decode it.
	if err := s.Validate(); err != nil {
		return root, Config{}, err
	}
	for _, b := range s.Contents.Builds {
		for _, out := range b.Outputs {
			src, ok := results[b.Name]
			if !ok {
				return root, Config{}, fmt.Errorf("missing result for build %q", b.Name)
			}
			root = root.File(llb.Copy(src, out.Source, out.Target, &llb.CopyInfo{
				CreateDestPath: true,
				ChownOpt:       &llb.ChownOpt{User: &llb.UserOpt{UID: out.UID}, Group: &llb.UserOpt{UID: out.GID}},
			}))
		}
	}
	for _, p := range s.Paths {
		if p.Path == "" || path.Clean(p.Path) != p.Path || !path.IsAbs(p.Path) || p.Path == "/" {
			return root, Config{}, fmt.Errorf("invalid runtime path %q", p.Path)
		}
		mode := os.FileMode(0644)
		if p.Type == "directory" {
			mode = 0755
		}
		if p.Mode != "" {
			n, err := strconv.ParseUint(strings.TrimPrefix(p.Mode, "0o"), 8, 32)
			if err != nil {
				return root, Config{}, fmt.Errorf("path %q has invalid mode %q", p.Path, p.Mode)
			}
			mode = os.FileMode(n)
		}
		owner := llb.WithUIDGID(p.UID, p.GID)
		switch p.Type {
		case "directory":
			root = root.File(llb.Mkdir(p.Path, mode, owner))
		case "file":
			root = root.File(llb.Mkfile(p.Path, mode, []byte(p.Content), owner))
		default:
			return root, Config{}, fmt.Errorf("unsupported path type %q", p.Type)
		}
	}
	if len(s.Accounts.Users) > 0 || len(s.Accounts.Groups) > 0 {
		var err error
		root, err = mergeAccounts(root, bootstrap, s.Accounts)
		if err != nil {
			return root, Config{}, err
		}
	}
	ports := make(map[string]struct{}, len(s.Ports))
	for _, p := range s.Ports {
		if !strings.Contains(p, "/") {
			p += "/tcp"
		}
		ports[p] = struct{}{}
	}
	env := make([]string, 0, len(s.Environment))
	for k, v := range s.Environment {
		env = append(env, k+"="+v)
	}
	// Stable ordering is important for reproducible image metadata.
	sortStrings(env)
	return root, Config{
		User: s.Accounts.RunAs, Env: env, WorkingDir: s.WorkDir,
		Entrypoint: append([]string(nil), s.Entrypoint...),
		Cmd:        append([]string(nil), s.Cmd...), ExposedPorts: ports,
	}, nil
}

func mergeAccounts(root, bootstrap llb.State, accounts spec.Accounts) (llb.State, error) {
	var passwd, group strings.Builder
	users := append([]spec.User{{Name: "root", UID: 0, GID: 0}}, accounts.Users...)
	groups := append([]spec.Group{{Name: "root", GID: 0}}, accounts.Groups...)
	userNames, userIDs := map[string]int{}, map[int]string{}
	for _, u := range users {
		if !validAccountName(u.Name) || u.UID < 0 || u.GID < 0 {
			return root, fmt.Errorf("invalid user account %q", u.Name)
		}
		if uid, ok := userNames[u.Name]; ok && uid != u.UID {
			return root, fmt.Errorf("conflicting UID for user %q", u.Name)
		}
		if name, ok := userIDs[u.UID]; ok && name != u.Name {
			return root, fmt.Errorf("conflicting users %q and %q have UID %d", name, u.Name, u.UID)
		}
		userNames[u.Name], userIDs[u.UID] = u.UID, u.Name
		fmt.Fprintf(&passwd, "%s:x:%d:%d::/home/%s:/sbin/nologin\n", u.Name, u.UID, u.GID, u.Name)
	}
	groupNames, groupIDs := map[string]int{}, map[int]string{}
	for _, g := range groups {
		if !validAccountName(g.Name) || g.GID < 0 {
			return root, fmt.Errorf("invalid group account %q", g.Name)
		}
		if gid, ok := groupNames[g.Name]; ok && gid != g.GID {
			return root, fmt.Errorf("conflicting GID for group %q", g.Name)
		}
		if name, ok := groupIDs[g.GID]; ok && name != g.Name {
			return root, fmt.Errorf("conflicting groups %q and %q have GID %d", name, g.Name, g.GID)
		}
		groupNames[g.Name], groupIDs[g.GID] = g.GID, g.Name
		for _, member := range g.Members {
			if !validAccountName(member) {
				return root, fmt.Errorf("invalid member %q in group %q", member, g.Name)
			}
		}
		fmt.Fprintf(&group, "%s:x:%d:%s\n", g.Name, g.GID, strings.Join(g.Members, ","))
	}
	// Generate desired records in the exec itself, merging group memberships
	// without discarding existing unrelated members.
	script := `set -eu
set -f
if [ -L /runtime/etc ] || [ -L /runtime/etc/passwd ] || [ -L /runtime/etc/group ]; then
  echo "refusing symlinked runtime account paths" >&2; exit 1
fi
mkdir -p /runtime/etc
touch /runtime/etc/passwd /runtime/etc/group
printf '%s' ` + shellQuote(passwd.String()) + ` > /tmp/cbuild-passwd
printf '%s' ` + shellQuote(group.String()) + ` > /tmp/cbuild-group
while IFS=: read -r name _ uid gid rest; do
  [ -n "$name" ] || continue
  old=$(awk -F: -v n="$name" -v i="$uid" '$1==n || $3==i {print $1 ":" $3 ":" $4}' /runtime/etc/passwd)
  if [ -n "$old" ]; then
    [ "$old" = "$name:$uid:$gid" ] || { echo "passwd collision for $name/$uid" >&2; exit 1; }
  else printf '%s\n' "$name:x:$uid:$gid:$rest" >> /runtime/etc/passwd; fi
done < /tmp/cbuild-passwd
while IFS=: read -r name _ gid members; do
  [ -n "$name" ] || continue
  old=$(awk -F: -v n="$name" -v i="$gid" '$1==n || $3==i {print $1 ":" $3 ":" $4}' /runtime/etc/group)
  if [ -n "$old" ]; then
    old_name=$(printf '%s' "$old" | cut -d: -f1)
    old_gid=$(printf '%s' "$old" | cut -d: -f2)
    old_members=$(printf '%s' "$old" | cut -d: -f3)
    [ "$old_name:$old_gid" = "$name:$gid" ] || { echo "group collision for $name/$gid" >&2; exit 1; }
    merged=
    oldifs=$IFS; IFS=,
    for member in $old_members $members; do
      case ",$merged," in *",$member,"*) ;; *) merged=${merged:+$merged,}$member ;; esac
    done
    IFS=$oldifs
    awk -F: -v n="$name" '$1!=n' /runtime/etc/group > /tmp/cbuild-group-out
    printf '%s:x:%s:%s\n' "$name" "$gid" "$merged" >> /tmp/cbuild-group-out
    cat /tmp/cbuild-group-out > /runtime/etc/group
  else printf '%s:x:%s:%s\n' "$name" "$gid" "$members" >> /runtime/etc/group; fi
done < /tmp/cbuild-group
`
	exec := bootstrap.Run(llb.Args([]string{"/bin/sh", "-ec", script}), llb.Network(llb.NetModeNone), llb.AddMount("/runtime", root))
	return exec.GetMount("/runtime"), nil
}

func validAccountName(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}
