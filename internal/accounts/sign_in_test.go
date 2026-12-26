package accounts_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/dbtest"
)

// signInRig is a store with ann in it, a clock that stands still, and a count of the passwords hashed.
type signInRig struct {
	*accounts.Store
	t      *testing.T
	d      dbtest.DB
	ann    accounts.Account
	now    time.Time
	hashes *atomic.Int64
}

func newSignInRig(t *testing.T) *signInRig {
	t.Helper()
	s, d := store(t)
	r := &signInRig{Store: s, t: t, d: d, now: time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)}
	s.Now = func() time.Time { return r.now }
	r.hashes = s.CountHashes()
	ann, err := s.Create(ctx, "ann", goodPassword)
	if err != nil {
		t.Fatal(err)
	}
	r.ann = ann
	r.hashes.Store(0)
	return r
}

// try signs in and is how long the caller must wait, 0 when its password was checked.
func (r *signInRig) try(username, password, addr string) (time.Duration, error) {
	r.t.Helper()
	before := r.hashes.Load()
	_, err := r.SignIn(ctx, username, password, addr)
	var wait *accounts.TooManyAttemptsError
	refused := errors.As(err, &wait)
	if want := map[bool]int64{true: 0, false: 1}[refused]; r.hashes.Load()-before != want {
		r.t.Fatalf("%s from %s (%v) hashed %d passwords, want %d", username, addr, err, r.hashes.Load()-before, want)
	}
	if refused {
		return wait.RetryAfter, err
	}
	return 0, err
}

func (r *signInRig) wrong(username, addr string) {
	r.t.Helper()
	if _, err := r.try(username, "not the password", addr); !errors.Is(err, accounts.ErrBadCredentials) {
		r.t.Fatalf("a wrong password for %s from %s: %v", username, addr, err)
	}
}

func (r *signInRig) right(addr string) {
	r.t.Helper()
	if _, err := r.try("ann", goodPassword, addr); err != nil {
		r.t.Fatalf("the right password from %s: %v", addr, err)
	}
}

func (r *signInRig) waits(username, addr string, want time.Duration) {
	r.t.Helper()
	if got, err := r.try(username, goodPassword, addr); got != want {
		r.t.Fatalf("%s from %s waits %v (%v), want %v", username, addr, got, err, want)
	}
}

func TestFailedSignInsWaitLongerPerAddress(t *testing.T) {
	t.Parallel()
	r := newSignInRig(t)
	const here, there = "192.0.2.10", "192.0.2.11"
	for range 5 {
		r.wrong("ann", here)
	}
	for _, wait := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second} {
		r.waits("ann", here, wait)
		r.waits("ann", here, wait) // a refused attempt lengthens nothing
		r.right(there)
		r.now = r.now.Add(wait - time.Microsecond)
		r.waits("ann", here, time.Microsecond)
		r.now = r.now.Add(time.Microsecond)
		r.wrong("nobody-"+wait.String(), here) // whatever the username
	}
	r.now = r.now.Add(time.Minute)
	r.right(here)
	for range 5 { // counted from none again
		r.wrong("ann", here)
	}
	r.waits("ann", here, 2*time.Second)
	r.now = r.now.Add(24 * time.Hour)
	r.wrong("ann", here)
	r.right(here)

	for range 30 { // the wait has a limit
		if _, err := r.try("nobody", "x", here); errors.Is(err, accounts.ErrBadCredentials) {
			continue
		}
		r.now = r.now.Add(15 * time.Minute)
	}
	if wait, _ := r.try("nobody", "x", here); wait != 15*time.Minute && wait != 0 {
		t.Errorf("after many failures the wait is %v, want at most 15 minutes", wait)
	}
}

// Failures from many addresses slow an account down, but never for longer than a minute at a time.
func TestFailuresFromManyAddressesSlowAnAccount(t *testing.T) {
	t.Parallel()
	r := newSignInRig(t)
	waited := 0
	for i := range 40 {
		addr := fmt.Sprintf("192.0.2.%d", i+1)
		if wait, err := r.try("ann", "not the password", addr); wait > time.Minute {
			t.Fatalf("attempt %d waits %v (%v), want at most a minute", i, wait, err)
		} else if wait > 0 {
			waited++
			r.now = r.now.Add(wait)
			r.wrong("ann", addr)
		}
	}
	if waited != 30 {
		t.Errorf("%d addresses had to wait, want every one after the tenth failure", waited)
	}
	r.waits("ann", "203.0.113.5", time.Minute)
	r.now = r.now.Add(time.Minute)
	r.right("203.0.113.5")
}

// others are addresses that sign in to username with a wrong password whenever they may.
type others struct {
	r        *signInRig
	username string
	next     map[string]time.Time
	addrs    []string
	checked  int
}

func (r *signInRig) others(username string, n int) *others {
	o := &others{r: r, username: username, next: map[string]time.Time{}}
	for i := range n {
		addr := fmt.Sprintf("2001:db8:0:%x::1", i)
		o.addrs, o.next[addr] = append(o.addrs, addr), r.now
	}
	return o
}

// tryNow has every address try at once, whatever it was told, and is how many passwords were checked.
func (o *others) tryNow() (checked int) {
	o.r.t.Helper()
	for _, addr := range o.addrs {
		wait, err := o.r.try(o.username, "not the password", addr)
		if errors.Is(err, accounts.ErrBadCredentials) {
			checked++
		}
		o.next[addr] = o.r.now.Add(wait)
	}
	o.checked += checked
	return checked
}

// until moves the clock to end, each address trying at the moment it was told to.
func (o *others) until(end time.Time) {
	o.r.t.Helper()
	for {
		first := o.addrs[0]
		for _, addr := range o.addrs {
			if o.next[addr].Before(o.next[first]) {
				first = addr
			}
		}
		if o.next[first].After(end) {
			o.r.now = end
			return
		}
		if o.next[first].After(o.r.now) {
			o.r.now = o.next[first]
		}
		wait, err := o.r.try(o.username, "not the password", first)
		if errors.Is(err, accounts.ErrBadCredentials) {
			o.checked++
		}
		o.next[first] = o.r.now.Add(wait)
	}
}

// An address that is told to wait for an account is let in when its time comes, although others fail
// at every chance they get. It needs no session, and need not have signed in before.
func TestAWaitForAnAccountIsNotMovedByOtherAddresses(t *testing.T) {
	t.Parallel()
	const mine = "198.51.100.7"
	for name, before := range map[string]func(r *signInRig){
		"a new address": func(*signInRig) {},
		"an address whose session expired": func(r *signInRig) {
			if _, _, err := r.StartSession(ctx, r.ann, accounts.SessionMetadata{ClientIP: mine}); err != nil {
				r.t.Fatal(err)
			}
			r.now = r.now.Add(accounts.SessionLife + time.Hour)
		},
		"an address that signed out": func(r *signInRig) {
			token, _, err := r.StartSession(ctx, r.ann, accounts.SessionMetadata{ClientIP: mine})
			if err != nil {
				r.t.Fatal(err)
			}
			if err := r.EndSession(ctx, token); err != nil {
				r.t.Fatal(err)
			}
		},
	} {
		for _, n := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s, %d others", name, n), func(t *testing.T) {
				t.Parallel()
				r := newSignInRig(t)
				before(r)
				o := r.others("ann", n)
				o.until(r.now.Add(10 * time.Minute))
				for i := range 6 { // the account waits whatever the others are at
					if wait, _ := r.try("ann", "not the password", fmt.Sprintf("203.0.113.%d", i+1)); wait > 0 {
						break
					}
				}
				wait, err := r.try("ann", goodPassword, mine)
				if limit := time.Duration(n+2) * time.Minute; wait <= 0 || wait > limit {
					t.Fatalf("the first try waits %v (%v), want at most %v", wait, err, limit)
				}
				o.until(r.now.Add(wait))
				r.right(mine)
			})
		}
	}
}

// However many addresses fail on one username, its passwords are checked about once a minute.
func TestAnAccountsLimitHoldsForAnyNumberOfAddresses(t *testing.T) {
	t.Parallel()
	for _, username := range []string{"ann", "nobody"} {
		for _, n := range []int{10, 100} {
			t.Run(fmt.Sprintf("%s from %d addresses for an hour", username, n), func(t *testing.T) {
				t.Parallel()
				r := newSignInRig(t)
				o := r.others(username, n)
				o.until(r.now.Add(time.Hour))
				t.Logf("%d passwords checked", o.checked)
				// ten before the first wait, six while waits grow, then one a minute
				if o.checked < 30 || o.checked > 76 {
					t.Errorf("%d passwords were checked, want 76 at most", o.checked)
				}
			})
		}
		t.Run(username+" from many addresses together", func(t *testing.T) {
			t.Parallel()
			r := newSignInRig(t)
			o := r.others(username, 300)
			if n := o.tryNow(); n != 10 {
				t.Errorf("%d passwords were checked at first, want 10", n)
			}
			for range 5 {
				r.now = r.now.Add(time.Minute)
				o.tryNow()
			}
			t.Logf("%d passwords checked in five minutes", o.checked)
			if o.checked > 21 {
				t.Errorf("%d passwords were checked within five minutes, want 21 at most", o.checked)
			}
			// Turns not used in time are gone: they do not add up.
			r.now = r.now.Add(time.Hour)
			if n := o.tryNow(); n > 3 {
				t.Errorf("%d turns were used at one moment while others wait, want 3 at most", n)
			}
			r.now = r.now.Add(23 * time.Hour)
			if n := o.tryNow(); n > 3 {
				t.Errorf("%d turns were used at one moment after all had passed, want 3 at most", n)
			}
		})
	}
}

// An address the account signed in from before does not queue behind others, long after its session
// is gone, and its own failures make it wait all the same.
func TestAnAddressSignedInFromBeforeDoesNotQueue(t *testing.T) {
	t.Parallel()
	const mine = "198.51.100.7"
	for name, end := range map[string]func(r *signInRig, token string) error{
		"signed out": func(r *signInRig, token string) error { return r.EndSession(ctx, token) },
		"session expired": func(r *signInRig, _ string) error {
			r.now = r.now.Add(accounts.SessionLife + time.Hour)
			return r.forget()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newSignInRig(t)
			if _, err := r.Create(ctx, "bob", goodPassword); err != nil {
				t.Fatal(err)
			}
			r.hashes.Store(0)
			r.right(mine)
			token, _, err := r.StartSession(ctx, r.ann, accounts.SessionMetadata{ClientIP: mine})
			if err != nil {
				t.Fatal(err)
			}
			if err := end(r, token); err != nil {
				t.Fatal(err)
			}
			o := r.others("ann", 100)
			o.tryNow()
			o.until(r.now.Add(10 * time.Minute))
			if wait, _ := r.try("ann", goodPassword, "198.51.100.99"); wait < time.Hour {
				t.Fatalf("a new address waits %v behind 90 others, want over an hour", wait)
			}
			soon := func() time.Duration {
				t.Helper()
				wait, err := r.try("ann", goodPassword, mine)
				if wait <= 0 || wait > time.Minute {
					t.Fatalf("the address waits %v (%v), want up to a minute", wait, err)
				}
				return wait
			}
			o.until(r.now.Add(soon()))
			r.right(mine)
			soon()
			o.until(r.now.Add(10 * time.Minute))
			o.until(r.now.Add(soon())) // the turn not used is gone, and there is another
			r.right(mine)

			// Its own failures count, whoever else signs in there.
			mineToo := &others{r: r, username: "ann", addrs: []string{mine}, next: map[string]time.Time{mine: r.now}}
			for end := r.now.Add(time.Hour); r.now.Before(end); {
				mineToo.until(r.now.Add(time.Minute))
				if _, err := r.SignIn(ctx, "bob", goodPassword, mine); err != nil {
					var wait *accounts.TooManyAttemptsError
					if !errors.As(err, &wait) {
						t.Fatal(err)
					}
				}
			}
			if mineToo.checked < 5 || mineToo.checked > 16 {
				t.Errorf("%d wrong passwords were checked there in an hour, want 16 at most", mineToo.checked)
			}
		})
	}
}

// forget has old rows deleted, as any failed sign-in does.
func (r *signInRig) forget() error {
	for range 3 {
		if _, err := r.SignIn(ctx, "someone-else", "x", "203.0.113.200"); !errors.Is(err, accounts.ErrBadCredentials) {
			return err
		}
	}
	return nil
}

// Signing in to one account does not clear what an address failed at on another, whatever sessions
// the other has there. The other's own success does.
func TestASuccessClearsNoFailuresOnAnotherAccount(t *testing.T) {
	t.Parallel()
	r := newSignInRig(t)
	const shared, home = "198.51.100.7", "198.51.100.8"
	if _, err := r.Create(ctx, "bob", goodPassword); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.StartSession(ctx, r.ann, accounts.SessionMetadata{ClientIP: shared}); err != nil {
		t.Fatal(err)
	}
	r.hashes.Store(0)
	guesses := func(username string, rounds int) (checked int) {
		t.Helper()
		for range rounds {
			for range 4 {
				if _, err := r.try(username, "not the password", shared); errors.Is(err, accounts.ErrBadCredentials) {
					checked++
				}
			}
			if _, err := r.try("bob", goodPassword, shared); err != nil {
				t.Fatalf("bob's own sign-in: %v", err)
			}
		}
		return checked
	}
	for _, username := range []string{"ann", "nobody"} {
		if n := guesses(username, 25); n != 5 {
			t.Errorf("%d of 100 wrong passwords for %s were checked with the clock still, want 5", n, username)
		}
	}
	r.waits("ann", shared, 2*time.Second)
	r.right(home) // ann's success elsewhere does not clear it either
	r.waits("ann", shared, 2*time.Second)
	r.now = r.now.Add(2 * time.Second)
	if n := guesses("ann", 5); n != 1 {
		t.Errorf("%d more were checked after the wait, want 1", n)
	}
	r.now = r.now.Add(4 * time.Second)
	r.right(shared)
	r.wrong("ann", shared) // counted from none again
}

// An unknown username waits just as an account does, and no username is stored.
func TestUnknownUsernamesWaitLikeKnownOnes(t *testing.T) {
	t.Parallel()
	const typed = "my-secret-typed-here"
	outcomes := func(username string) (out []string) {
		r := newSignInRig(t)
		for i := range 60 { // from new addresses, and from some again
			wait, err := r.try(username, "not the password", fmt.Sprintf("192.0.2.%d", i%17+1))
			out = append(out, fmt.Sprintf("%v %v", wait, err))
			r.now = r.now.Add(time.Second)
		}
		rows, err := r.d.Owner.Query(ctx, `SELECT to_jsonb(b)::text FROM sign_in_backoffs b`)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(stored) == 0 {
			t.Fatalf("stored %q, %v", stored, err)
		}
		if all := strings.Join(stored, "\n"); strings.Contains(all, username) {
			t.Errorf("the username is stored: %s", all)
		}
		return out
	}
	known, unknown := outcomes("ann"), outcomes(typed)
	if !slices.Equal(known, unknown) {
		t.Errorf("a known username gets\n%s\nand an unknown one\n%s", strings.Join(known, "\n"), strings.Join(unknown, "\n"))
	}
	if !strings.Contains(strings.Join(known, ""), "too many") {
		t.Error("neither ever waited")
	}
}

// Attempts made at once are counted before any password is checked, and one that never got to
// check its password does not count.
func TestSignInsAtOnceAndCanceledOnes(t *testing.T) {
	t.Parallel()
	r := newSignInRig(t)
	var checked atomic.Int64
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := r.SignIn(ctx, "ann", "not the password", "192.0.2.10"); errors.Is(err, accounts.ErrBadCredentials) {
				checked.Add(1)
			}
		})
	}
	wg.Wait()
	if n := checked.Load(); n != 5 || r.hashes.Load() != 5 {
		t.Errorf("%d of 12 attempts at once had their password checked, with %d hashes, want 5", n, r.hashes.Load())
	}

	free := r.FillHashSlots()
	for range 8 {
		c, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		if _, err := r.SignIn(c, "ann", goodPassword, "192.0.2.20"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("a sign-in that never got a slot: %v", err)
		}
		cancel()
	}
	free()
	r.right("192.0.2.20")
}

func TestAddressesOfOneNetworkCountTogether(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"192.0.2.1", "192.0.2.2", false},
		{"192.0.2.1", "::ffff:192.0.2.1", true},
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"fd00:1:2:3::1", "fd00:1:2:3::2", false},
		{"", "not an address", true},
	} {
		if a, b := accounts.AddressSubject(c.a), accounts.AddressSubject(c.b); (a == b) != c.same {
			t.Errorf("%q counts as %q and %q as %q, want the same: %v", c.a, a, c.b, b, c.same)
		}
	}
}
