package manifest

// egress.go — what each plugin may reach on the internet, and the credentials the
// host holds for it.
//
// A plugin makes no outbound connection of its own: its HTTP calls go to the host
// over its session, and the host makes them (internal/egress). What the host
// permits is read from here, per app, so the list of who may call whom is one
// place and a change to it is a reviewed diff. An app with no row may call no one.
//
// Hosts are exact names, "*.domain" for the subdomains of a domain, or "*" for an
// app whose targets a tenant supplies. A name alone means ports 80 and 443. Every
// call, whatever the row, is refused at the connect when the address is not a
// public one, so "*" is not a way to the cluster.

// EgressKey is a credential the host adds to calls to Host, read from the secret
// store at Secret, so the plugin never holds it. A header of that name the plugin
// sets is replaced.
type EgressKey struct {
	Host, Header, Prefix, Secret string
}

// EgressRule is one app's outbound allowance.
type EgressRule struct {
	Hosts []string
	// Inflight bounds the app's concurrent calls; zero is the host's default.
	Inflight int
	Keys     []EgressKey
}

// Egress is every app that makes its calls through the host.
var Egress = map[string]EgressRule{
	// Email sends through the provider the org configured: SendGrid, SES or SNS.
	"email": {Hosts: []string{"api.sendgrid.com", "api.eu.sendgrid.com", "email.*.amazonaws.com", "sns.*.amazonaws.com"}},
	// Provider is every OAuth and API connector an org can attach, several of them
	// on hosts the org names (a self-hosted GitLab, a Salesforce instance).
	"provider": {Hosts: []string{"*"}},
	// Git imports and mirrors from forges the org names.
	"git": {Hosts: []string{"*"}},
}
