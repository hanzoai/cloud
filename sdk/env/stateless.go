package env

// StatelessKey enables pure-stateless pod mode: no local-filesystem flock
// writer lease (.writer.lock), no embedded PubSub JetStream store dir,
// leader-elected o11y rule evaluation, and no eager /var/lib/cloud MkdirAll
// when remote SQL/KV/PubSub/Object backends are configured.
const StatelessKey = "CLOUD_STATELESS"

// Stateless reports whether this process is running in pure-stateless mode
// (CLOUD_STATELESS=true).
func Stateless() bool {
	return Bool(StatelessKey, false)
}
