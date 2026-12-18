package identity

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"

	"bridge/internal/config"
	"bridge/internal/store"
)

type fakeSlackDir struct {
	users   map[string]SlackUser
	members []string
	lookups int
}

func (f *fakeSlackDir) User(ctx context.Context, id string) (SlackUser, error) {
	f.lookups++
	u, ok := f.users[id]
	if !ok {
		return SlackUser{}, fmt.Errorf("no user %s", id)
	}
	return u, nil
}
func (f *fakeSlackDir) ChannelMembers(ctx context.Context, ch string) ([]string, error) {
	return f.members, nil
}

type fakeDiscordDir struct{ members []DiscordMember }

func (f *fakeDiscordDir) Member(id string) (DiscordMember, bool) {
	for _, m := range f.members {
		if m.ID == id {
			return m, true
		}
	}
	return DiscordMember{}, false
}
func (f *fakeDiscordDir) Members() []DiscordMember { return f.members }
func (f *fakeDiscordDir) RoleName(id string) (string, bool) {
	return map[string]string{"9": "mods"}[id], id == "9"
}
func (f *fakeDiscordDir) ChannelName(id string) (string, bool) { return "other-chan", true }
func (f *fakeDiscordDir) Emoji(name string) (string, bool) {
	if name == "blob" {
		return "<:blob:42>", true
	}
	return "", false
}

type fakeRoles struct {
	mu     sync.Mutex
	roles  map[string]string
	next   int
	extra  int // roles in the server that are not stand-ins
	events []string
}

func (f *fakeRoles) CreateRole(ctx context.Context, name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprint(f.next)
	f.roles[id] = name
	f.events = append(f.events, "create "+name)
	return id, nil
}
func (f *fakeRoles) RenameRole(ctx context.Context, id, name string) error {
	f.roles[id] = name
	f.events = append(f.events, "rename "+name)
	return nil
}
func (f *fakeRoles) DeleteRole(ctx context.Context, id string) error {
	f.events = append(f.events, "delete "+f.roles[id])
	delete(f.roles, id)
	return nil
}
func (f *fakeRoles) RoleCount(ctx context.Context) (int, error) { return len(f.roles) + f.extra, nil }
func (f *fakeRoles) RoleExists(id string) bool                  { _, ok := f.roles[id]; return ok }

func setup(t *testing.T) (*Directory, *fakeSlackDir, *fakeRoles, Resolver) {
	t.Helper()
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Defaults()
	cfg.Pairs = []config.Pair{{Name: "main", SlackChannel: "CMAIN00001", DiscordGuild: "1", DiscordChannel: "777"}}
	sd := &fakeSlackDir{
		users: map[string]SlackUser{
			"UALICE": {ID: "UALICE", Name: "alice"},
			"UBOB":   {ID: "UBOB", Name: "bob"},
			"UBOT":   {ID: "UBOT", Name: "deploybot", IsBot: true},
		},
		members: []string{"UALICE", "UBOB", "UBOT"},
	}
	dd := &fakeDiscordDir{members: []DiscordMember{
		{ID: "301", Username: "carol_c", GlobalName: "Carol"},
		{ID: "302", Username: "dan", Nick: "Danny"},
		{ID: "303", Username: "sam1", GlobalName: "Sam"},
		{ID: "304", Username: "sam2", Nick: "sam"},
	}}
	roles := &fakeRoles{roles: map[string]string{}}
	d := New(cfg, st, sd, dd, roles, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := d.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d, sd, roles, Resolver{Dir: d, Pair: cfg.Pairs[0]}
}

func TestStandinSyncLifecycle(t *testing.T) {
	ctx := context.Background()
	d, sd, roles, r := setup(t)
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if len(roles.roles) != 2 {
		t.Fatalf("roles %v (bots must not get one)", roles.roles)
	}
	text, ping := r.SlackUser("UALICE", "")
	roleID, _ := d.standinRole("UALICE")
	if text != "<@&"+roleID+">" || ping != "" {
		t.Fatalf("mention %q ping %q", text, ping)
	}
	if got := r.DiscordRole(roleID); got != "<@UALICE>" {
		t.Fatalf("role -> slack %q", got)
	}

	// Rename follows a display name change.
	sd.users["UALICE"] = SlackUser{ID: "UALICE", Name: "alice w"}
	d.SlackUserChanged(sd.users["UALICE"])
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if roles.roles[roleID] != "alice w (slack)" {
		t.Fatalf("not renamed: %v", roles.roles)
	}

	// Bob leaves the channel: his role goes.
	sd.members = []string{"UALICE", "UBOT"}
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if len(roles.roles) != 1 {
		t.Fatalf("roles after leave %v", roles.roles)
	}
	if text, _ := r.SlackUser("UBOB", ""); text != "@bob" {
		t.Fatalf("former member mention %q", text)
	}

	// Alice links her Discord account: role deleted, mentions become real.
	code, err := d.StartLink(ctx, "UALICE")
	if err != nil {
		t.Fatal(err)
	}
	name, err := d.CompleteLink(ctx, code, "301")
	if err != nil || name != "alice w" {
		t.Fatalf("link: %q %v", name, err)
	}
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if len(roles.roles) != 0 {
		t.Fatalf("role kept after linking: %v", roles.roles)
	}
	if text, ping := r.SlackUser("UALICE", ""); text != "<@301>" || ping != "301" {
		t.Fatalf("linked mention %q %q", text, ping)
	}
	if got := r.DiscordUser("301"); got != "<@UALICE>" {
		t.Fatalf("discord->slack linked %q", got)
	}

	// Unlinking brings the role back.
	if ok, err := d.Unlink(ctx, "UALICE"); !ok || err != nil {
		t.Fatalf("unlink %v %v", ok, err)
	}
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if len(roles.roles) != 1 {
		t.Fatalf("role not restored: %v", roles.roles)
	}
}

func TestStandinRecreatedIfDeletedOnDiscord(t *testing.T) {
	ctx := context.Background()
	d, _, roles, _ := setup(t)
	d.SyncStandins(ctx)
	for id := range roles.roles {
		delete(roles.roles, id) // an admin deletes the roles by hand
	}
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if len(roles.roles) != 2 {
		t.Fatalf("roles %v", roles.roles)
	}
}

func TestStandinRoleCap(t *testing.T) {
	ctx := context.Background()
	d, _, roles, r := setup(t)
	roles.extra = maxRoles - reservedRoles - 1 // room for one more
	if err := d.SyncStandins(ctx); err != nil {
		t.Fatal(err)
	}
	if len(roles.roles) != 1 {
		t.Fatalf("cap not enforced: %v", roles.roles)
	}
	// Whoever missed out is mentioned as plain text.
	a, _ := r.SlackUser("UALICE", "")
	b, _ := r.SlackUser("UBOB", "")
	if (a[0] == '@') == (b[0] == '@') {
		t.Fatalf("expected exactly one plain mention: %q %q", a, b)
	}
}

func TestStandinNameLength(t *testing.T) {
	d, _, _, _ := setup(t)
	long := string(make([]rune, 0))
	for i := 0; i < 150; i++ {
		long += "é"
	}
	if n := []rune(d.StandinName(long)); len(n) != maxRoleName {
		t.Fatalf("len %d", len(n))
	}
}

func TestResolverNamesAndEntities(t *testing.T) {
	_, sd, _, r := setup(t)
	if id, ok := r.DiscordMemberByName("carol"); !ok || id != "301" {
		t.Fatalf("by global name: %q %v", id, ok)
	}
	if id, ok := r.DiscordMemberByName("DANNY"); !ok || id != "302" {
		t.Fatalf("by nick: %q %v", id, ok)
	}
	if _, ok := r.DiscordMemberByName("sam"); ok {
		t.Fatal("ambiguous name matched")
	}
	if got := r.DiscordUser("302"); got != "@Danny" {
		t.Fatalf("display name %q", got)
	}
	if got := r.DiscordRole("9"); got != "@mods" {
		t.Fatalf("role %q", got)
	}
	if got := r.DiscordChannel("777"); got != "<#CMAIN00001>" {
		t.Fatalf("bridged channel %q", got)
	}
	if got := r.SlackChannel("CMAIN00001", "general"); got != "<#777>" {
		t.Fatalf("slack bridged channel %q", got)
	}
	if got := r.SlackChannel("COTHER", "random"); got != "#random" {
		t.Fatalf("slack other channel %q", got)
	}
	if e, ok := r.DiscordEmoji("blob"); !ok || e != "<:blob:42>" {
		t.Fatalf("emoji %q", e)
	}
	// Users are cached.
	r.SlackUserName("UBOB")
	r.SlackUserName("UBOB")
	if sd.lookups != 1 {
		t.Fatalf("lookups %d", sd.lookups)
	}
}
