// Command seed populates the customer-service store with a set of "normal"
// customers plus one "noisy" customer, each subscribed to a single event type
// and pointed at the mock-receiver (docs/TESTING.md §2).
//
// It seeds only the customer-service's own database (the one -database-url
// points at). Each area owns its database independently, so the seeder never
// touches the event-handler's DB — the services migrate their own schema on
// boot. Point -database-url at whatever database that instance serves.
//
// The seeding logic itself lives in the pure, store.Store-driven seed
// function so it can be exercised against store.NewMemory() in tests without
// a live Postgres instance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/auth"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
	"github.com/giantbeaver9/st6-practice/customer-service/internal/store"
)

// options holds the seeder's inputs, decoupled from the flag package so the
// seed function is directly unit-testable.
type options struct {
	ReceiverBase   string
	Customers      int
	EventType      string
	Password       string
	NoisyID        string
	NoisyBehavior  string
	NormalBehavior string
	SlowMs         int
}

// summary reports what seed did, for main's final printout.
type summary struct {
	NormalCount int
	NoisyID     string
	CustomerIDs []string
	EventType   string
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[seed] ")

	databaseURL := flag.String("database-url", "", "customer-service DSN (falls back to DATABASE_URL env)")
	storeKind := flag.String("store", "postgres", "postgres|memory")
	receiverBase := flag.String("receiver-base", "", "mock-receiver base URL, e.g. http://localhost:9099")
	customers := flag.Int("customers", 0, "number of normal customers to seed (cust-000..cust-(N-1))")
	eventType := flag.String("event-type", "order.created", "event type every seeded customer subscribes to")
	password := flag.String("password", "pw", "plaintext password hashed and stored for every seeded customer")
	noisyID := flag.String("noisy-id", "noisy", "customer id of the noisy-neighbor customer")
	noisyBehavior := flag.String("noisy-behavior", "ok", "ok|slow|err|flaky behavior for the noisy customer's endpoint")
	normalBehavior := flag.String("normal-behavior", "ok", "behavior for every normal customer's endpoint")
	slowMs := flag.Int("slow-ms", 2000, "delay in ms passed to /slow endpoints (?ms=)")
	flag.Parse()

	dsn := *databaseURL
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}

	ctx := context.Background()

	st, err := buildStore(ctx, *storeKind, dsn)
	if err != nil {
		log.Fatalf("store init: %v", err)
	}
	defer st.Close()

	opts := options{
		ReceiverBase:   *receiverBase,
		Customers:      *customers,
		EventType:      *eventType,
		Password:       *password,
		NoisyID:        *noisyID,
		NoisyBehavior:  *noisyBehavior,
		NormalBehavior: *normalBehavior,
		SlowMs:         *slowMs,
	}

	sum, err := seed(ctx, st, opts)
	if err != nil {
		log.Fatalf("seed: %v", err)
	}

	log.Printf("seeded %d normal customer(s) + noisy customer %q, event-type=%s",
		sum.NormalCount, sum.NoisyID, sum.EventType)
	log.Printf("customer ids: %s", strings.Join(sum.CustomerIDs, ", "))
}

// buildStore selects the persistence backend, mirroring
// cmd/customerservice/main.go's buildStore.
func buildStore(ctx context.Context, kind, dsn string) (store.Store, error) {
	switch kind {
	case "postgres", "":
		if dsn == "" {
			return nil, errors.New("-store=postgres requires -database-url or DATABASE_URL")
		}
		return store.NewPostgres(ctx, dsn)
	case "memory":
		return store.NewMemory(), nil
	default:
		return nil, fmt.Errorf("unknown -store: %q", kind)
	}
}

// seed upserts the normal customers (cust-000..cust-(N-1)) plus one noisy
// customer into st, each with one endpoint row for opts.EventType. It is
// idempotent: re-running with the same opts upserts the same rows rather
// than duplicating them. This is the pure core the seed command wraps; it
// takes a store.Store so it is directly testable against store.NewMemory().
func seed(ctx context.Context, st store.Store, opts options) (summary, error) {
	var sum summary
	sum.EventType = opts.EventType

	passwordHash, err := auth.HashPassword(opts.Password)
	if err != nil {
		return sum, fmt.Errorf("seed: hash password: %w", err)
	}

	width := idWidth(opts.Customers)
	for i := 0; i < opts.Customers; i++ {
		id := fmt.Sprintf("cust-%0*d", width, i)
		if err := seedCustomer(ctx, st, id, passwordHash, opts.ReceiverBase, opts.NormalBehavior, opts.SlowMs, opts.EventType); err != nil {
			return sum, err
		}
		sum.CustomerIDs = append(sum.CustomerIDs, id)
	}
	sum.NormalCount = opts.Customers

	if err := seedCustomer(ctx, st, opts.NoisyID, passwordHash, opts.ReceiverBase, opts.NoisyBehavior, opts.SlowMs, opts.EventType); err != nil {
		return sum, err
	}
	sum.NoisyID = opts.NoisyID
	sum.CustomerIDs = append(sum.CustomerIDs, opts.NoisyID)

	return sum, nil
}

// seedCustomer upserts one customer's credentials and its single endpoint
// row, subscribed and delivery-enabled, pointed at receiverBase+behavior's
// path with the customer id encoded as the c= query param.
func seedCustomer(ctx context.Context, st store.Store, id, passwordHash, receiverBase, behavior string, slowMs int, eventType string) error {
	if err := st.UpsertCustomer(ctx, id, passwordHash); err != nil {
		return fmt.Errorf("seed: upsert customer %s: %w", id, err)
	}

	url, err := buildURL(receiverBase, behavior, slowMs, id)
	if err != nil {
		return fmt.Errorf("seed: customer %s: %w", id, err)
	}

	ep := model.Endpoint{
		EventType:  eventType,
		Subscribed: true,
		URL:        url,
		Deliver:    true,
	}
	if err := st.UpsertEndpoint(ctx, id, ep); err != nil {
		return fmt.Errorf("seed: upsert endpoint %s: %w", id, err)
	}
	return nil
}

// idWidth returns the zero-pad width for cust-NNN ids covering indices
// 0..n-1: at least 3 digits, widening automatically past cust-999.
func idWidth(n int) int {
	const minWidth = 3
	if n <= 1 {
		return minWidth
	}
	if digits := len(strconv.Itoa(n - 1)); digits > minWidth {
		return digits
	}
	return minWidth
}

// behaviorPath maps a behavior name to its mock-receiver path (docs/TESTING.md
// §2's behavior->path table), including the -slow-ms query param for "slow".
func behaviorPath(behavior string, slowMs int) (string, error) {
	switch behavior {
	case "ok":
		return "/ok", nil
	case "err":
		return "/err", nil
	case "slow":
		return fmt.Sprintf("/slow?ms=%d", slowMs), nil
	case "flaky":
		return "/flaky", nil
	case "bad":
		return "/bad", nil
	default:
		return "", fmt.Errorf("unknown behavior %q (want ok|err|slow|flaky|bad)", behavior)
	}
}

// buildURL builds one customer's endpoint URL: receiverBase + the behavior's
// path, with c=<customerID> appended (? if the path has no query yet, else
// &). E.g. buildURL("https://mock", "slow", 2000, "noisy") ->
// "https://mock/slow?ms=2000&c=noisy".
func buildURL(receiverBase, behavior string, slowMs int, customerID string) (string, error) {
	path, err := behaviorPath(behavior, slowMs)
	if err != nil {
		return "", err
	}

	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return receiverBase + path + sep + "c=" + customerID, nil
}
