"""A large subscription account pool for the Resources quotas performance tests (#32560)."""
import os
import time


def pool_response(count):
    now = time.time()

    def iso(timestamp):
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(timestamp))

    def window(label, minutes, used, seconds_left):
        return {"label": label, "window_minutes": minutes, "used_percent": used, "resets_at": iso(now + seconds_left)}

    claude_count = (count * 3 + 2) // 5
    accounts = []
    for number in range(1, count + 1):
        provider = "claude" if number <= claude_count else "codex"
        name = f"pool-{provider}-{number:03d}"
        short = window("5h", 300, (number * 17) % 101, 3600 + (number * 3571) % (4 * 3600))
        week = window("7d", 10080, (number * 37 + 11) % 101, 86400 + (number * 131071) % (6 * 86400))
        if number % 3 == 0:
            week["protect_percent"] = 90 + number % 10
        account = {
            "id": name, "provider": provider, "name": name, "sources": ["Relay"],
            "sampled_at": iso(now - (number * 137) % 600), "windows": [short, week],
        }
        if number % 25 == 0:
            account.update(stale=True, problem="unreachable")
        accounts.append(account)
    return {"accounts": accounts, "checked_at": iso(now)}


def register(d):
    d.help("MOCK_USAGE=pool  Subscription Quotas account pool. MOCK_USAGE_ACCOUNTS sets the count (default 300, #32560)")
    if os.environ.get("MOCK_USAGE") == "pool":
        count = int(os.environ.get("MOCK_USAGE_ACCOUNTS", "300"))
        d.hub.mock_usage_windows = lambda: pool_response(count)
