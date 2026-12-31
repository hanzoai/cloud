# Generated from typed ops. Do not edit.
# Every struct and method below is derived from one op's In and Out, and
# every offset from the layout the op-call plane encodes against.

package settings

struct View {
    Product    text       @0
    Config     bytes      @8
    SecretKeys list<text> @16
    UpdatedAt  text       @24
    CreatedAt  text       @32
}

struct prefsView {
    Prefs     bytes @0
    UpdatedAt i64   @8
}

struct productIn {
    Product text @0
}

interface settings {
    # Reads the caller org's configuration for one product (for
    # `profile` and `feedback`, the caller's own), with every
    # secret field MASKED — only the names of the set secrets come back, never their
    # values, which live in KMS. A product the org has never configured is not a 404:
    # it answers 200 with an empty config object, so the console's Settings tab always
    # renders and merges its own display defaults on top.
    get_settings_by_product(req: productIn) returns (rep: View)
    # Returns the signed-in caller's OWN preference document — the theme,
    # density and pinned nav that follow them across every Hanzo surface. There is no
    # path to another user's preferences: not for an org admin, not for a platform
    # SuperAdmin, because the subject is built from the validated credential and is the
    # mandatory predicate on the read. A caller who has never saved anything gets an
    # empty document at 200, never a 404, so the user menu always renders.
    get_settings_pref() returns (rep: prefsView)
}

# ---------------------------------------------------------------------
# 2 op(s) here. What follows is what this schema does not carry.
#
# blocked (2) — the op is absent; the field has no wire form:
#   put_settings_by_product  settingsReq.Config  map[string]interface {}  (map)
#   put_settings_by_product  settingsReq.Secrets  map[string]string  (map)
