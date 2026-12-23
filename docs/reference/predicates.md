# Skipper Predicates

Predicates are used to decide which route will handle an incoming request. Routes can contain multiple
predicates. A request will match a route only if all the predicates of the route match. See the description of
the route matching mechanism here: [Route matching](../tutorials/basics.md#route-matching).

Example route with a Host, Method and Path match predicates and a backend:

```
all: Host(/^my-host-header\.example\.org$/) && Method("GET") && Path("/hello") -> "http://127.0.0.1:1234/";
```

## Security consideration

**Routing is not a security feature!**
Please use [auth filters](filters.md#authentication-and-authorization) to make sure routes are secure.

Known security issues in predicates:

- [ForwardedHost](#forwardedhost) can be forged by the client if proxy layer in front of skipper does not handle it.
- [JWTPayloadAnyKV](#jwtpayloadanykv), [JWTPayloadAllKV](#jwtpayloadallkv), [JWTPayloadAnyKVRegexp, JWTPayloadAllKVRegexp](#jwtpayloadanykvregexp-jwtpayloadallkvregexp) are not validating that JWT is valid for performance reasons
- [QueryParam](#queryparam) can be tricked by a duplicate key, example: `?k1=foo&k1=bar`
- [Source](#source) and [SourceFromLast](#sourcefromlast) can be byassed via XFF header controlled by the client, if the front layer load balancer does not make sure that the client IP is set in the expected order.
- [ClientIP](#clientip) can be tricked if the attacker is able to forge its IP.
- [OTelBaggage](#otelbaggage) can be tricked if the attacker adds valid OTEL http headers into their HTTP request.

### Path normalisation and security

The priority matcher applies the same path normalisation as the regular
routing table. Specifically, `httppath.Clean` is run on `request.URL.Path`
before matching, which resolves dot-segments and collapses duplicate
slashes. This means:

| Incoming path | Normalised to | Matches `Path("/admin")` |
|---|---|---|
| `/admin` | `/admin` | yes |
| `//admin` | `/admin` | yes |
| `/../admin` | `/admin` | yes |
| `/safe/../admin` | `/admin` | yes |
| `/%61%64%6d%69%6e` | `/admin` | yes |
| `/admin/` | `/admin/` | no (trailing slash is preserved) |
| `/admin/../other` | `/other` | no |
| `/admin%2F..%2Fother` | `/other` | no |

Operators should be aware that a path-traversal sequence that resolves
**to** a protected path will be correctly caught by the priority route.
Sequences that resolve **away** from the protected path fall through to
the regular routing table.

To protect an entire path subtree rather than a single path, use
`PathSubtree` instead of `Path`:

```eskip
block_subtree: PathSubtree("/admin") -> status(403) -> inlineContent("Forbidden") -> <shunt>;
```

`PathSubtree("/admin")` matches `/admin`, `/admin/`, `/admin/settings`,
and any deeper path — including traversal sequences that normalise into
the subtree.

If you want to block all requests that contain path traversal `../` or path confusion `/` vs `%2F` patterns,
you can use [priority routes](../operation/operation.md#priority-routes).

Example route passed to `-priority-routes` or `-priority-routes-file`:

```eskip
block_path_traversal: UrlRawPathRegexp(/[.][.][/]/) -> status(403) -> inlineContent("Forbidden") -> <shunt>;
block_path_connfusion: UrlRawPathRegexp(/%2[fF]/) -> status(403) -> inlineContent("Forbidden") -> <shunt>;
```

## Predicate arguments

The predicate arguments can be strings, regular expressions or numbers (float64, int). In the eskip syntax
representation:

* strings are surrounded by double quotes (`"`). When necessary, characters can be escaped by `\`, e.g. `\\` or `\"`.
* regular expressions are a [re2 regular expression](https://github.com/google/re2/wiki/Syntax), surrounded by
* `/`, e.g. `/^www\.example\.org(:\d+)?$/`. When a predicate expects a regular expression as an argument, the string representation with double quotes can be used, as well.
* numbers are regular (decimal) numbers like `401` or `1.23456`. The eskip syntax doesn't define a limitation on the size of the numbers, but the underlying implementation currently relies on the float64 values of the Go runtime.

Other higher level argument types must be represented as one of the above types. E.g. it is a convention to
represent time duration values as strings, parseable by [time.Duration](https://pkg.go.dev/time#ParseDuration)).

## The path tree

There is an important difference between the evaluation of the [Path](#path) or [PathSubtree](#pathsubtree) predicates, and the
evaluation of all the other predicates ([PathRegexp](#pathregexp) belonging to the second group). Find an explanation in the
[Route matching](../tutorials/basics.md#route-matching) section explanation section.

### Path

The path predicate is used to match the path in HTTP request line. It accepts a single argument, that can be a
fixed path like "/some/path", or it can contain wildcards. There can be only zero or one path predicate in a
route.

**Wildcards:**

Wildcards can be put in place of one or more path segments in the path, e.g. "/some/:dir/:name", or the path can
end with a free wildcard like `"/some/path/*param"`, where the free wildcard can match against a sub-path with
multiple segments. Note, that this solution implicitly supports the glob standard, e.g. `"/some/path/**"` will
work as expected. The wildcards must follow a `/`.

The arguments are available to the filters while processing the matched requests, but
currently only a few built-in filters utilize them, and they can be used rather only from custom filter
extensions.

**Known bug:**

There is a known bug with how predicates of the form `Path("/foo/*")` are currently handled. Note the wildcard
defined with `*` doesn't have a name here. Wildcards must have a name, but Skipper currently does not reject
these routes, resulting in undefined behavior.

**Invalid patterns:**

Free wildcards (`*` or `**`) **must be at the end of the path**. Using a free wildcard in the middle of the path
is invalid and will result in the error `free wildcard param should be last`. If you need to match a path segment
in the middle, use a named parameter (`:param`) instead.

**Trailing slash:**

By default, `Path("/foo")` and `Path("/foo/")` are not equivalent. Ignoring the trailing slash can be toggled
with the `-ignore-trailing-slash` command line flag.

**Examples:**

```
Path("/foo/bar")     //   /foo/bar
Path("/foo/bar/")    //   /foo/bar/, unless started with -ignore-trailing-slash
Path("/foo/:id")     //   /foo/_anything
Path("/foo/:id/baz") //   /foo/_anything/baz
Path("/foo/*rest")   //   /foo/bar/baz
Path("/foo/**")      //   /foo/bar/baz
```

### PathSubtree

The path subtree predicate behaves similar to the path predicate, but it matches the exact path in the
definition and any sub path below it. The subpath is automatically provided among the path parameters with the
name `*`. If a free wildcard is appended to the definition, e.g. `PathSubtree("/some/path/*rest")`, the free
wildcard name is used instead of `*`. The simple wildcards behave similar to the Path predicate. The main
difference between `PathSubtree("/foo")` and `Path("/foo/**")` is that the PathSubtree predicate always ignores
the trailing slashes.

**Examples:**

```
PathSubtree("/foo/bar")
PathSubtree("/")
PathSubtree("/foo/*rest")
```

### PathRegexp

Regular expressions to match the path. It uses Go's standard library
regexp package to match, which is based on
[re2 regular expression syntax](https://github.com/google/re2/wiki/Syntax).

Parameters:

* PathRegexp (regex)

A route can contain more than one PathRegexp predicates. It can be also used in combination with the Path
predicate.

```
Path("/colors/:name/rgb-value") && PathRegexp("^/colors/(red|green|blue|cyan|magenta|pink|yellow)/")
-> returnRGB()
-> <shunt>
```

Further examples:

```
PathRegexp("^/foo/bar")
PathRegexp("/foo/bar$")
PathRegexp("/foo/bar/")
PathRegexp("^/foo/(bar|qux)")
```

### Special Path Matching Predicates

These predicates work on not normalized data of the `Request.URL`:

- [Path](https://pkg.go.dev/net/url#URL.Path)
- [RawPath](https://pkg.go.dev/net/url#URL.RawPath)

You can use these to match in special cases like:

- double slash: `/foo/bar//`
- percent encoded path: `/foo%2f/bar`

#### UrlPathPrefix

In the default case for path prefix scan you want to use [PathSubtree](#pathsubtree).

Similar to [PathRegexp](#pathregexp) — belongs to the second evaluation group, not the path tree.
Matching is similar to [PathSubtree](#pathsubtree) but this here is working on not normalized path data without tree lookup.

Matches if the decoded request path (`request.URL.Path`) starts with the given prefix string.
The request path in this predicate is not normalized so it can contain double slashes for example.

Because Skipper does not use Go's `http.ServeMux`, double slashes in the request path are **not**
redirected and are preserved in `URL.Path`. `UrlPathPrefix` can therefore match paths with double slashes.
For paths containing percent-encoded characters such as `%2F`, use [UrlRawPathPrefix](#urlrawpathprefix).

Parameters:

* UrlPathPrefix (string)

Examples:

```
UrlPathPrefix("/api/")
UrlPathPrefix("/foo/bar")
UrlPathPrefix("//special")      // matches a path starting with double slash
UrlPathPrefix("/path/items//")  // matches a path with double slash suffix
```

#### UrlPathRegexp

In the default case for path regexp match you want to use [PathRegexp](#pathregexp).

Similar to [PathRegexp](#pathregexp) but working on not normalized path data.
Matches the decoded request path (`request.URL.Path`) against a regular expression.

Because Skipper does not use Go's `http.ServeMux`, double slashes are preserved in `URL.Path` and
can be matched with a regexp. For percent-encoded characters such as `%2F`, use [UrlRawPathRegexp](#urlrawpathregexpmatch).

Parameters:

* UrlPathRegexp (regex)

Examples:

```
UrlPathRegexp("^/api/v[0-9]+/")
UrlPathRegexp("/foo/bar$")
UrlPathRegexp("^//foo")         // matches a path starting with double slash
UrlPathRegexp("^/foo/bar//")    // matches a path with double slash suffix
```

#### UrlRawPathPrefix

In the default case for path prefix scan you want to use [PathSubtree](#pathsubtree).

Similar to [PathRegexp](#pathregexp) — belongs to the second evaluation group, not the path tree.
Matching is similar to [PathSubtree](#pathsubtree) but this here is working on not normalized raw path data without tree lookup.


Matches if the **raw (URL-encoded) request path** (`request.URL.RawPath`) starts with the given prefix string.
Falls back to `URL.Path` when the URL contains no percent-encoded characters.

Use this specifically when the path contains percent-encoded reserved characters such as `%2F` (encoded
slash) that Go's HTTP server decodes into `/` in `request.URL.Path`. For plain double slash matching, [UrlPathPrefix](#urlpathprefix)
is sufficient since double slashes are not percent-encoded and appear directly in `request.URL.Path`.

Parameters:

* UrlRawPathPrefix (string)

Examples:

```
UrlRawPathPrefix("/api%2F")
UrlRawPathPrefix("/tenant%2Fname/resource")
```

Caveat:

In case [RawPath](https://pkg.go.dev/net/url#URL.RawPath) is not an empty string, a `<loopback>` backend will result that a changed path via [setPath()](filters.md#setpath) will not be visible to the next route match for UrlRawPathPrefix.

```
r1: * -> setPath("%2F") -> <loopback>;
r2: UrlRawPathPrefix("%2F") -> status(200) -> inlineContent("here") -> <shunt>;
```

Any call that reaches route `r1` will loop forever.


#### UrlRawPathRegexp

Similar to [PathRegexp](#pathregexp) but matches against the **raw (URL-encoded) request path** (`request.URL.RawPath`).
Falls back to `request.URL.Path` when the URL contains no percent-encoded characters.

Use this specifically when you need regexp matching on paths containing percent-encoded reserved
characters such as `%2F`. For plain double slashes, [UrlPathRegexp](#urlpathregexpmatch) is sufficient.

Parameters:

* UrlRawPathRegexp (regex)

Examples:

```
UrlRawPathRegexp("%2F")
UrlRawPathRegexp("^/api%2F[a-z]+")
```

Caveat:

In case [RawPath](https://pkg.go.dev/net/url#URL.RawPath) is not an empty string, a `<loopback>` backend will result that a changed path via [setPath()](filters.md#setpath) will not be visible to the next route match for UrlRawPathRegexp.

```
r1: * -> setPath("%2F") -> <loopback>;
r2: UrlRawPathRegexp("%2F") -> status(200) -> inlineContent("here") -> <shunt>;
```

Any call that reaches route `r1` will loop forever.

## Host

Regular expressions that the host header in the request must match.

Parameters:

* Host (regex)

Examples:

```
Host(/^my-host-header\.example\.org$/)
Host(/header\.example\.org$/)
```

## HostAny

Evaluates to true if request host exactly equals any of the configured hostnames.

Parameters:

* hostnames (string)

Examples:

```
HostAny("www.example.org", "www.example.com")
HostAny("localhost:9090")
```

## Forwarded header predicates

Uses standardized Forwarded header ([RFC 7239](https://tools.ietf.org/html/rfc7239))

More info about the header: [MDN](https://developer.mozilla.org/en-US/docs/Web/HTTP/Headers/Forwarded)

If multiple proxies chain values in the header, as a comma separated list, the predicates below will only match
the last value in the chain for each part of the header.

Example: Forwarded: host=example.com;proto=https, host=example.org

- `ForwardedHost(/^example\.com$/)` - does not match
- `ForwardedHost(/^example\.org$/)` - matches
- `ForwardedHost(/^example\.org$/) && ForwardedProtocol("https")` - matches
- `ForwardedHost(/^example\.org$/) && ForwardedProtocol("http")` - does not match
- `ForwardedHost(/^example\.com$/) && ForwardedProtocol("https")` - does not match


### ForwardedHost

Regular expressions that the forwarded host header in the request must match.

Parameters:

* Host (regex)

Examples:

```
ForwardedHost(/^my-host-header\.example\.org$/)
ForwardedHost(/header\.example\.org$/)
```

### ForwardedProtocol

Protocol the forwarded header in the request must match.

Parameters:

* Protocol (string)

Only "http" and "https" values are allowed

Examples:

```
ForwardedProtocol("http")
ForwardedProtocol("https")
```

## Weight

By default, the weight (priority) of a route is determined by the number of defined predicates.

If you want to give a route more priority, you can give it more weight.

Parameters:

* Weight (int)

Example where `route2` has more priority because it has more predicates:

```
route1: Path("/test") -> "http://www.zalando.de";
route2: Path("/test") && True() -> "http://www.zalando.de";
```

Example where `route1` has more priority because it has more weight:

```
route1: Path("/test") && Weight(100) -> "http://www.zalando.de";
route2: Path("/test") && True() && True() -> "http://www.zalando.de";
```

## True

Does always match. Before `Weight` predicate existed this was used to give a route more weight.

Example where `route2` has more weight.

```
route1: Path("/test") -> "http://www.zalando.de";
route2: Path("/test") && True() -> "http://www.github.com";
```

## False

Does not match. Can be used to disable certain routes.

Example where `route2` is disabled.

```
route1: Path("/test") -> "http://www.zalando.de";
route2: Path("/test") && False() -> "http://www.github.com";
```

## Shutdown

Evaluates to true if Skipper is shutting down. Can be used to create customized healthcheck.

```
health_up: Path("/health") -> inlineContent("OK") -> <shunt>;
health_down: Path("/health") && Shutdown() -> status(503) -> inlineContent("shutdown") -> <shunt>;
```

## Method

The HTTP method that the request must match. HTTP methods are one of
GET, HEAD, PATCH, POST, PUT, DELETE, OPTIONS, CONNECT, TRACE, QUERY.

Parameters:

* Method (string)

Examples:

```
Method("GET")
Method("OPTIONS")
Method("QUERY")
```

## Methods

The HTTP method that the request must match. HTTP methods are one of
GET, HEAD, PATCH, POST, PUT, DELETE, OPTIONS, CONNECT, TRACE, QUERY.

Parameters:

* Method (...string) methods names

Examples:

```
Methods("GET")
Methods("OPTIONS", "POST")
Methods("OPTIONS", "POST", "patch")
Methods("GET", "QUERY")
```

## Header

A header key and exact value that must be present in the request. Note
that Header("Key", "Value") is equivalent to HeaderRegexp("Key", "^Value$").

Parameters:

* Header (string, string)

Examples:

```
Header("X-Forwarded-For", "192.168.0.2")
Header("Accept", "application/json")
```

## HeaderRegexp

A header key and a regular expression, where the key must be present
in the request and one of the associated values must match the
expression.

Parameters:

* HeaderRegexp (string, regex)

Examples:

```
HeaderRegexp("X-Forwarded-For", "^192\.168\.0\.[0-2]?[0-9]?[0-9]")
HeaderRegexp("Accept", "application/(json|xml)")
```

## Cookie

Matches if the specified cookie is set in the request.

Parameters:

* Cookie (string, regex) name and value match

Examples:

```
Cookie("alpha", /^enabled$/)
```

## Auth

Authorization header based match.

### JWTPayloadAnyKV

Match the route if at least one of the base64 decoded JWT content
matches the key value configuration.

Parameters:

* Key-Value pairs (...string), odd index is the key of the JWT
  content and even index is the value of the JWT content

Examples:

```
JWTPayloadAnyKV("iss", "https://accounts.google.com")
JWTPayloadAnyKV("iss", "https://accounts.google.com", "email", "skipper-router@googlegroups.com")
```

### JWTPayloadAllKV

Match the route if all of the base64 decoded JWT content
matches the key value configuration.

Parameters:

* Key-Value pairs (...string), odd index is the key of the JWT
  content and even index is the value of the JWT content

Examples:

```
JWTPayloadAllKV("iss", "https://accounts.google.com")
JWTPayloadAllKV("iss", "https://accounts.google.com", "email", "skipper-router@googlegroups.com")
```

### JWTPayloadAnyKVRegexp, JWTPayloadAllKVRegexp

Behaves exactly the same as `JWTPayloadAnyKV`, `JWTPayloadAllKV`,
but the expected values are regular expressions that will be matched
against the JWT value.

Examples:

```
JWTPayloadAllKVRegexp("iss", "^https://")
JWTPayloadAnyKVRegexp("iss", "^https://")
```

### HeaderSHA256

Matches if SHA-256 hash of the header value (known as [pre-shared key](https://en.wikipedia.org/wiki/Pre-shared_key) or secret)
equals any of the configured hash values.
Several hash values could be used to match multiple secrets e.g. during secret rotation.

Hash values only hide secrets from parties that have access to the source of Skipper routes.
Authentication strength depends on the strength of the secret value so e.g.
`HeaderSHA256("X-Secret", "2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b")`
is not stronger than just `Header("X-Secret", "secret")`.

The secret value must be kept secret, must be used by a single client and must be rotated periodically.
See below how to generate random secret value using [OpenSSL](https://www.openssl.org/docs/man1.1.1/man1/rand.html).

Parameters:

* header name (string)
* one or more hex-encoded SHA-256 hashes of the matching header values (string)

Secure secret value example:
```sh
#
# 1. Generate cryptographically secure pseudo random secret header value:
# - length of at least 32 bytes (the size of the SHA-256 output)
# - encode as -base64 or -hex to get ASCII text value
#
SECRET=$(openssl rand -base64 32)
echo $SECRET
3YchPsliGjBXvyl/ncLWEI8/loKGrj/VNM4garxWEmA=

#
# 2. Get SHA-256 hash of the secret header value to use as HeaderSHA256 argument:
# - use echo -n to not output the trailing newline
#
echo -n $SECRET | sha256sum
a6131ba920df753c8109500cc11818f7192336d06532f6fa13009c2e4f6e1841  -
```
```
// 3. Configure route to match hash of the secret value
HeaderSHA256(
    "X-Secret",
    "a6131ba920df753c8109500cc11818f7192336d06532f6fa13009c2e4f6e1841"
) -> inlineContent("ok\n") -> <shunt>
```
```sh
# 4. Test secret value
curl -H "X-Secret: $SECRET" http://localhost:9090
```

Secret rotation example:
```
// To rotate secret:
// * add new secret - both old and new secrets match during rotation
// * update client to use new secret
// * remove old secret
HeaderSHA256(
    "X-Secret",
    "cba06b5736faf67e54b07b561eae94395e774c517a7d910a54369e1263ccfbd4", // SHA256("old")
    "11507a0e2f5e69d5dfa40a62a1bd7b6ee57e6bcd85c67c9b8431b36fff21c437"  // SHA256("new")
) -> inlineContent("ok\n") -> <shunt>
```

[Basic access authentication](https://en.wikipedia.org/wiki/Basic_access_authentication) example:
```
anon: * -> setResponseHeader("WWW-Authenticate", `Basic realm="foo", charset="UTF-8"`) -> status(401) -> <shunt>;
auth: HeaderSHA256(
    "Authorization",
    "caae07e42ed8d231a58edcde95782b0feb67186172c18c89894ce4c2174df137", // SHA256("Basic " + BASE64("test:123£"))
    "157da8472590f0ce0a7c651bd79aecb5cc582944fcf76cbabada915d333deee8"  // SHA256("Basic " + BASE64("Aladdin:open sesame"))
) -> inlineContent("ok\n") -> <shunt>;
```

## Interval

An interval implements custom predicates to match routes only during some period of time.

There are three predicates: Between, Before and After. All
predicates can be created using the date represented as:
* a string in RFC3339 format (see https://golang.org/pkg/time/#pkg-constants)
* a string in RFC3339 format without numeric timezone offset and a location name corresponding to a file in the IANA Time Zone database
* an `int64` or `float64` number corresponding to the given Unix time in seconds since January 1, 1970 UTC. `float64` number will be converted into `int64` number

### After

Matches if the request is after the specified time

Parameters:

* After (string) RFC3339 datetime string
* After (string, string) RFC3339 datetime string without timezone offset, location name
* After (int) unixtime in seconds

Examples:

```
After("2016-01-01T12:00:00+02:00")
After("2021-02-18T00:00:00", "Europe/Berlin")
After(1451642400)
```

### Before

Matches if the request is before the specified time

Parameters:

* Before (string) RFC3339 datetime string
* Before (string, string) RFC3339 datetime string without timezone offset, location name
* Before (int) unixtime in seconds

Examples:

```
Before("2016-01-01T12:00:00+02:00")
Before("2021-02-18T00:00:00", "Europe/Berlin")
Before(1451642400)
```

### Between

Matches if the request is between the specified timeframe

Parameters:

* Between (string, string) RFC3339 datetime string, from - till
* Between (string, string, string) RFC3339 datetime string without timezone offset, from - till and a location name
* Between (int, int) unixtime in seconds, from - till

Examples:

```
Between("2016-01-01T12:00:00+02:00", "2016-02-01T12:00:00+02:00")
Between("2021-02-18T00:00:00", "2021-02-18T01:00:00", "Europe/Berlin")
Between(1451642400, 1454320800)
```

## Cron

Matches routes when the given cron-like expression matches the system time.

Parameters:

* [Cron](https://en.wikipedia.org/wiki/Cron#CRON_expression)\-like expression. See [the package documentation](https://pkg.go.dev/github.com/sarslanhan/cronmask#New) for supported & unsupported features. Expressions are expected to be in the same time zone as the system that generates the `time.Time` instances.


Examples:

```
// match everything
Cron("* * * * *")
// match only when the hour is between 5-7 (inclusive)
Cron("* 5-7, * * *")
// match only when the hour is between 5-7, equal to 8, or between 12-15
Cron("* 5-7,8,12-15 * * *")
// match only when it is weekdays
Cron("* * * * 1-5")
// match only when it is weekdays & working hours
Cron("* 7-18 * * 1-5")
```

## QueryParam

Match request based on the Query Params in URL

Parameters:

* QueryParam (string) name
* QueryParam (string, regex) name and value match

Examples:

```
// matches http://example.org?bb=a&query=withvalue
QueryParam("query")

// Even a query param without a value
// matches http://example.org?bb=a&query=
QueryParam("query")

// matches with regexp
// matches http://example.org?bb=a&query=example
QueryParam("query", "^example$")

// matches with regexp and multiple values of query param
// matches http://example.org?bb=a&query=testing&query=example
QueryParam("query", "^example$")
```

## Source

Source implements a custom predicate to match routes based on
the source IP or X-Forwarded-For header of a request.

Parameters:

* Source (string, ..) varargs with IPs or CIDR

Examples:

```
// only match requests from 1.2.3.4
Source("1.2.3.4")

// only match requests from 1.2.3.0 - 1.2.3.255
Source("1.2.3.0/24")

// only match requests from 1.2.3.4 and the 2.2.2.0/24 network
Source("1.2.3.4", "2.2.2.0/24")
```

### SourceFromLast

The same as [Source](#source), but use the last part of the
X-Forwarded-For header to match the network. This seems to be only
used in the popular loadbalancers from AWS, ELB and ALB, because they
put the client-IP as last part of the X-Forwarded-For headers.

Parameters:

* SourceFromLast (string, ..) varargs with IPs or CIDR

Examples:

```
SourceFromLast("1.2.3.4", "2.2.2.0/24")
```

## ClientIP

ClientIP implements a custom predicate to match routes based on
the client IP of a request.

Parameters:

* ClientIP (string, ..) varargs with IPs or CIDR

Examples:

```
// only match requests from 1.2.3.4
ClientIP("1.2.3.4")

// only match requests from 1.2.3.0 - 1.2.3.255
ClientIP("1.2.3.0/24")

// only match requests from 1.2.3.4 and the 2.2.2.0/24 network
ClientIP("1.2.3.4", "2.2.2.0/24")
```

## Tee

The Tee predicate matches a route when a request is spawn from the
[teeLoopback](filters.md#teeloopback) filter as a tee request, using
the same provided label.

Parameters:

* tee label (string): the predicate will match only those requests that
  were spawn from a teeLoopback filter using the same label.

See also:

* [teeLoopback filter](filters.md#teeloopback)
* [Shadow Traffic Tutorial](../tutorials/shadow-traffic.md)

## Traffic

Traffic implements a predicate to control the matching probability for
a given route by setting its weight.

The probability for matching a route is defined by the mandatory first
parameter, that must be a decimal number between 0.0 and 1.0 (both
inclusive).

The optional second argument is used to specify the cookie name for
the traffic group, in case you want to use stickiness. Stickiness
allows all subsequent requests from the same client to match the same
route. Stickiness of traffic is supported by the optional third
parameter, indicating whether the request being matched belongs to the
traffic group of the current route. If yes, the predicate matches
ignoring the chance argument.


Parameters:

* Traffic (decimal) valid values [0.0, 1.0]
* Traffic (decimal, string, string) session stickiness

Examples:

non-sticky:

```
// hit by 10% percent chance
v2:
    Traffic(.1) ->
    "https://api-test-green";

// hit by remaining chance
v1:
    * ->
    "https://api-test-blue";
```

stickiness:

```
// hit by 5% percent chance
cartTest:
    Traffic(.05, "cart-test", "test") && Path("/cart") ->
    responseCookie("cart-test", "test") ->
    "https://cart-test";

// hit by remaining chance
cart:
    Path("/cart") ->
    responseCookie("cart-test", "default") ->
    "https://cart";

// hit by 15% percent chance
catalogTestA:
    Traffic(.15, "catalog-test", "A") ->
    responseCookie("catalog-test", "A") ->
    "https://catalog-test-a";

// hit by 30% percent chance
catalogTestB:
    Traffic(.3, "catalog-test", "B") ->
    responseCookie("catalog-test", "B") ->
    "https://catalog-test-b";

// hit by remaining chance
catalog:
    * ->
    responseCookie("catalog-test", "default") ->
    "https://catalog";
```

## TrafficSegment

TrafficSegment predicate requires two number arguments $min$ and $max$
from an interval $[0, 1]$ (from zero included to one included) and $min <= max$.

Let $r$ be one-per-request uniform random number value from $[0, 1)$.
TrafficSegment matches if $r$ belongs to an interval from $[min, max)$.
Upper interval boundary $max$ is excluded to simplify definition of
adjacent intervals - the upper boundary of the first interval
then equals lower boundary of the next and so on, e.g. $[0, 0.25)$ and $[0.25, 1)$.

This predicate has weight of -1 and therefore does not affect route weight.

Parameters:

* min (decimal) from an interval [0, 1]
* max (decimal) from an interval [0, 1], min <= max

Example of routes splitting traffic in 50%+30%+20% proportion:

```
r50: Path("/test") && TrafficSegment(0.0, 0.5) -> <shunt>;
r30: Path("/test") && TrafficSegment(0.5, 0.8) -> <shunt>;
r20: Path("/test") && TrafficSegment(0.8, 1.0) -> <shunt>;
```

## ContentLengthBetween

The ContentLengthBetween predicate matches a route when a request content length header value is between min and max provided values.
In case the client does not specify the content length value then the predicate will not match.

Parameters:

* min (int): the lower bound (inclusive) for the content length check. The value must be greater than or equal to 0.
* max (int): the upper bound (exclusive) for the content length check. The value must be greater than `min`.

Examples:

```
// matches the range from 0 to 999
ContentLengthBetween(0, 1000)

// matches the range from 1000 to 9999
ContentLengthBetween(1000, 10000)
```

## OpenTelemetry - OTel

[OpenTelemetry](https://opentelemetry.io/) (short OTel) based
predicates are able to match based on OTel data.

### OTelBaggage

OpenTelemetry defined Baggage as [W3C spec](https://www.w3.org/TR/baggage/).
OTelBaggage predicate is able to match the Baggage item by key or by key and value.

The example matches the key of a baggage item key `foo` regardless of value or properties:

```
OTelBaggage("foo")
```

The example matches the key of baggage item key `foo` with its corresponding value `bar`:

```
OTelBaggage("foo", "bar")
```

The baggage available to this predicate is extracted from the incoming
request headers using a [TextMapPropagator](https://pkg.go.dev/go.opentelemetry.io/otel/propagation#TextMapPropagator).

When OpenTelemetry is configured (the `OpenTelemetry` YAML option), the
predicate uses the same globally configured propagator as the rest of
OpenTelemetry, built from the `propagators` option or `OTEL_PROPAGATORS`.
Otherwise, it reads the `OTEL_PROPAGATORS` environment variable directly,
following the [autoprop conventions](https://pkg.go.dev/go.opentelemetry.io/contrib/propagators/autoprop),
defaulting to the W3C `tracecontext` and `baggage` propagators when unset so
the W3C `baggage` HTTP header works out of the box. Setting other
propagators, such as `ottrace`, additionally extracts baggage from their
respective header formats (e.g. OpenTracing's `ot-baggage-*` headers, which
also require valid `ot-tracer-*` headers in the same request).

This predicate never matches if the effective propagator list is `none`, or
does not include a baggage-extracting propagator such as `baggage` or
`ottrace`. If a request carries baggage in more than one propagator's
format, only the **last** propagator in the list that finds a non-empty
baggage header is used - that extraction replaces the entire baggage set,
not just keys with the same name. For example, with `ottrace,baggage`, a
request sending both `ot-baggage-*` headers and a `baggage` header only ever
matches on `baggage` header items; the `ot-baggage-*` items are discarded
entirely. To avoid this, send baggage in only one format per request.

## TLS

Predicates matching client certificate data to route.  Predicates do
not validate a certificate. Forged, untrusted or outdated certificates
are not checked, so they produce the same result as good certificates.
If you want to make sure a client certificate is valid you have to use [mTLS filters](filters.md#tls)

Example cert:

```
certificate:
    Data:
        Version: 3 (0x2)
        Serial Number:
            06:ee:d0:29:33:81:81:ca:10:83:d7:ea:32:c0:25:65:9a:37
        Signature Algorithm: sha256WithRSAEncryption
        Issuer: C = US, O = Let's Encrypt, CN = YR2
        Validity
            Not Before: Sep  1 07:20:15 2026 GMT
            Not After : Nov 30 07:20:14 2026 GMT
        Subject: CN = www.zalando.de
        Subject Public Key Info:
            Public Key Algorithm: rsaEncryption
                Public-Key: (2048 bit)
                Modulus:
                    00:d7:03:90:5b:f5:5f:81:06:55:4c:3a:fa:c0:1d:
                    3f:11:7c:56:be:61:e4:e4:a9:75:4e:59:44:94:8e:
					...
                    c4:c7:df:5d:23:01:d8:8f:7d:df:c5:09:b6:cd:9c:
                    55:ef
                Exponent: 65537 (0x10001)
        X509v3 extensions:
            X509v3 Key Usage: critical
                Digital Signature, Key Encipherment
            X509v3 Extended Key Usage:
                TLS Web Server Authentication
            X509v3 Basic Constraints: critical
                CA:FALSE
            X509v3 Subject Key Identifier:
                9E:8D:E5:5A:EF:7A:29:0C:F8:4A:45:88:43:27:D0:88:39:12:4D:35
            X509v3 Authority Key Identifier:
                40:15:2D:26:79:ED:32:20:9E:DF:9A:72:1D:D6:32:1F:81:0C:81:0C
            Authority Information Access:
                CA Issuers - URI:http://yr2.i.lencr.org/
            X509v3 Subject Alternative Name:
                DNS:en.zalando.de, DNS:ficheproduit.zalando.fr, DNS:fr.zalando.be, DNS:fr.zalando.ch, DNS:it.zalando.ch, DNS:www.zalando.at, DNS:www.zalando.be, DNS:www.zalando.bg, DNS:www.zalando.ch, DNS:www.zalando.co.uk, DNS:www.zalando.cz, DNS:www.zalando.de, DNS:www.zalando.dk, DNS:www.zalando.ee, DNS:www.zalando.es, DNS:www.zalando.fi, DNS:www.zalando.fr, DNS:www.zalando.gr, DNS:www.zalando.hr, DNS:www.zalando.hu, DNS:www.zalando.ie, DNS:www.zalando.it, DNS:www.zalando.lt, DNS:www.zalando.lu, DNS:www.zalando.lv, DNS:www.zalando.nl, DNS:www.zalando.no, DNS:www.zalando.pl, DNS:www.zalando.pt, DNS:www.zalando.ro, DNS:www.zalando.se, DNS:www.zalando.si, DNS:www.zalando.sk
	            URI:spiffe://example.org/ns/prod/sa/frontend, IP Address:192.168.1.50, IP Address:10.0.4.12
				...
```

The predicates show an example match of the shown certificate data.

### TLSClientIssuerCN

Checks the CN of the referenced Issuer.

Example:

```
TLSClientIssuerCN("YR2")
```

### TLSClientIssuerDN

Checks the DN of the referenced Issuer.

Example:

```
TLSClientIssuerDN("C=US,O=Let's Encrypt,CN=YR2")
```

### TLSClientCN

Checks the Subject CN of the certificate.

Example:

```
TLSClientCN("www.zalando.de")
```

### TLSClientSanDNS

Checks X509v3 Subject Alternative Name DNS entries.

Example:

```
TLSClientSanDNS("en.zalando.de", "www.zalando.dk")
```


### TLSClientSanCIDR

Checks X509v3 Subject Alternative Name included IP and CIDR entries.

Example:

```
TLSClientSanCIDR("192.168.1.0/24")
```


### TLSClientSanIP

Checks X509v3 Subject Alternative Name included IP entries.

Example:

```
TLSClientSanIP("192.168.1.50")
```

### TLSClientSanURI

Checks X509v3 Subject Alternative Name included URI entries.
Has DNS based label whildcard and path based globbing support.

Example:

```
TLSClientSanURI("spiffe://example.org/ns/prod/sa/frontend")
TLSClientSanURI("spiffe://example.org/ns/prod/*")
TLSClientSanURI("spiffe://*.org/ns/prod/*")
```

### JA4

Matches requests based on the client's 
[JA4](https://github.com/FoxIO-LLC/ja4) TLS fingerprint
computed from the initial `ClientHello` handshake message.

Accepts one or more fingerprint strings and matches if the
connection's JA4 fingerprint equals any of them.

Example:

```
//Single Fingerprint:
JA4("t13d1516h2_8daaf6152771_b186095e22b6")

//Multiple fingerprints:
JA4("t13d1516h2_8daaf6152771_b186095e22b6", "t13d1517h2_8daaf6152771_b0da82dd1658")
```

Note: The fingerprint is captured from the TLS `ClientHello` 
on the connection accepted by Skipper. For plain HTTP connections
or when TLS cannot be parsed, the predicate does not match.
