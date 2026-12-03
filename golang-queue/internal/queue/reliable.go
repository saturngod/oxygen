package queue

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// Reliable claiming: a job is moved atomically from the queue into a shared
// processing list (BLMOVE) instead of being popped. While a worker holds it, the
// worker keeps a lease key alive. If the worker dies, the lease expires and the
// Recoverer moves the job back onto the queue, so a crash or kill no longer
// leaves the media file stuck in `progress` with no job anywhere.
const (
	leaseTTL          = 2 * time.Minute
	leaseRefreshEvery = 30 * time.Second
	recoverEvery      = time.Minute
)

func processingKey(queueKey string) string { return queueKey + ":processing" }
func attemptsKey(queueKey string) string   { return queueKey + ":attempts" }
func leaseKey(queueKey, jobID string) string {
	return queueKey + ":lease:" + jobID
}

// requeueScript moves one entry from the processing list back to the consumer
// end of the queue only if it is still there, so concurrent recoverers in
// several worker processes cannot requeue the same job twice.
var requeueScript = redis.NewScript(`
if redis.call('LREM', KEYS[1], 1, ARGV[1]) > 0 then
	redis.call('RPUSH', KEYS[2], ARGV[1])
	return 1
end
return 0
`)

// lease keeps a claimed job's lease alive until release is called.
type lease struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func acquireLease(ctx context.Context, rdb *redis.Client, key string, log *slog.Logger) *lease {
	if err := rdb.Set(ctx, key, "1", leaseTTL).Err(); err != nil {
		log.Error("set job lease failed", "err", err, "key", key)
	}

	hbCtx, cancel := context.WithCancel(ctx)
	l := &lease{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		ticker := time.NewTicker(leaseRefreshEvery)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if err := rdb.Set(hbCtx, key, "1", leaseTTL).Err(); err != nil && hbCtx.Err() == nil {
					log.Warn("refresh job lease failed", "err", err, "key", key)
				}
			}
		}
	}()
	return l
}

func (l *lease) release() {
	l.cancel()
	<-l.done
}

// Recoverer returns jobs whose worker died back to the queue.
type Recoverer struct {
	rdb      *redis.Client
	queueKey string
	log      *slog.Logger
	// suspects holds processing-list entries seen without a lease on the last
	// pass. An entry is only requeued when it is still lease-less one pass
	// later, which covers the brief gap between BLMOVE and the first lease SET.
	suspects map[string]struct{}
}

func NewRecoverer(rdb *redis.Client, queueKey string) *Recoverer {
	return &Recoverer{
		rdb:      rdb,
		queueKey: queueKey,
		log:      slog.With("component", "recoverer", "queue_key", queueKey),
		suspects: map[string]struct{}{},
	}
}

func (r *Recoverer) Run(ctx context.Context) {
	ticker := time.NewTicker(recoverEvery)
	defer ticker.Stop()
	for {
		r.Sweep(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Sweep performs one recovery pass.
func (r *Recoverer) Sweep(ctx context.Context) {
	entries, err := r.rdb.LRange(ctx, processingKey(r.queueKey), 0, -1).Result()
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error("list processing jobs failed", "err", err)
		}
		return
	}

	leased := make(map[string]bool, len(entries))
	for _, raw := range entries {
		id := jobIDOf(raw)
		if id == "" {
			// Undecodable entries can never be processed; drop them.
			r.rdb.LRem(ctx, processingKey(r.queueKey), 1, raw)
			continue
		}
		exists, err := r.rdb.Exists(ctx, leaseKey(r.queueKey, id)).Result()
		if err != nil {
			r.log.Error("check job lease failed", "err", err, "media_file_id", id)
			return
		}
		leased[raw] = exists > 0
	}

	toRequeue, nextSuspects := planRecovery(entries, leased, r.suspects)
	r.suspects = nextSuspects

	for _, raw := range toRequeue {
		moved, err := requeueScript.Run(ctx, r.rdb, []string{processingKey(r.queueKey), r.queueKey}, raw).Int()
		if err != nil {
			r.log.Error("requeue orphaned job failed", "err", err)
			continue
		}
		if moved == 1 {
			r.log.Warn("requeued job from dead worker", "media_file_id", jobIDOf(raw))
		}
		delete(r.suspects, raw)
	}
}

// planRecovery decides which processing entries to requeue now and which to
// remember as suspects for the next pass.
func planRecovery(entries []string, leased map[string]bool, suspects map[string]struct{}) ([]string, map[string]struct{}) {
	var toRequeue []string
	next := map[string]struct{}{}
	for _, raw := range entries {
		isLeased, known := leased[raw]
		if !known || isLeased {
			continue
		}
		if _, seen := suspects[raw]; seen {
			toRequeue = append(toRequeue, raw)
			continue
		}
		next[raw] = struct{}{}
	}
	return toRequeue, next
}

func jobIDOf(raw string) string {
	var probe struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return ""
	}
	return probe.ID
}
