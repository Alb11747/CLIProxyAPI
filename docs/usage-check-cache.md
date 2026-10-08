# Management usage-check cache

The management `POST /v0/management/api-call` endpoint shares a five-second,
in-memory cache for these upstream GET requests with no request body:

- `https://api.anthropic.com/api/oauth/usage`
- `https://chatgpt.com/backend-api/wham/usage`
- `https://chatgpt.com/backend-api/wham/rate-limit-reset-credits`

An account must be selected. Keys include the account ID, resolved request
headers (including credentials), URL, host override, and proxy settings. Only
SHA-256 digests are retained as keys. Identical concurrent checks share one
upstream request; a disconnected client does not cancel other clients' checks.
The existing 60-second management timeout still bounds each upstream request.

HTTP 200 and 429 results are cached for five seconds from response completion.
Caching 429s prevents polling bursts from amplifying provider rate limits.
Authentication, transport, and other upstream errors are not cached. There is
no stale-result fallback. At most 1,024 responses are retained, each with at
most 64 KiB of body and header strings. Larger responses still reach callers
but are not retained. Expired entries are removed on reads and insertions;
the cache is cleared by restarting the process.

Other API calls, including inference and reset-credit consumption, bypass the
cache. Existing authorization checks still run for every management request.
