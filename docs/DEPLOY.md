# Deploying to Render (free) + Neon (free Postgres)

Everything the app needs comes from environment variables. You paste one
value (the database URL) into Render's dashboard and never into a chat, a
commit, or a file in the repo. Render generates `JWT_SECRET` itself.

Total time: about 15 minutes.

## 0. Push the repo to GitHub

Render deploys from a Git repository. Create an **empty** repo named
`ledgerd` on GitHub (no README or license, so the first push is clean), then:

```sh
git remote add origin git@github.com:<your-username>/ledgerd.git
git push -u origin main
```

## 1. Create the database on Neon

1. Go to <https://neon.tech> and sign up (GitHub login is fine).
2. **Create project**:
   - Name: `ledgerd`
   - Postgres version: 16 (17 also works)
   - Region: **AWS Asia Pacific (Singapore)**: the same region as the Render
     service below, so every query does not cross an ocean.
3. On the project dashboard click **Connect**. In the dialog:
   - Branch `main`, database `neondb`, role `neondb_owner` (the defaults).
   - **Turn "Connection pooling" OFF.** You want the *direct* URL: its host
     does **not** contain `-pooler`.
     Why: the pooled endpoint is PgBouncer in transaction mode. Our
     migrations take a session-level advisory lock, and the pool sets a
     per-connection `statement_timeout`; both need a real session.
4. Copy the URL. It looks like
   `postgresql://neondb_owner:****@ep-xxxx.ap-southeast-1.aws.neon.tech/neondb?sslmode=require`.
   Keep it on your clipboard only.

You do **not** need to create tables: migrations run automatically when the
app starts.

## 2. Create the web service on Render

1. Go to <https://render.com> and sign up with GitHub.
2. **New → Blueprint**, connect your GitHub account if asked, pick the
   `ledgerd` repo. Render reads `render.yaml` from the repo.
3. Render shows one service, `ledgerd`, and asks for the values marked
   `sync: false`:
   - `DATABASE_URL`: paste the Neon direct URL from step 1.4.
4. Click **Apply**. The first deploy builds the Docker image (3-6 minutes
   on the free tier). Watch **Logs**. You should see:
   ```
   {"level":"INFO","msg":"migrations applied",...}
   {"level":"INFO","msg":"http server listening","addr":"[::]:10000","version":"..."}
   ```
5. The service URL is shown at the top, e.g.
   `https://ledgerd-xxxx.onrender.com`.

If the deploy fails with `startup failed ... connect to database`: the URL
is wrong or is the pooled one. Fix it under **Environment → DATABASE_URL**
and click **Manual Deploy → Deploy latest commit**.

## 3. Smoke test

```sh
URL=https://ledgerd-xxxx.onrender.com     # yours
curl $URL/healthz                         # {"status":"ok"}
curl $URL/readyz                          # {"status":"ready"}
open $URL/docs                            # Swagger UI: sign up, log in, Authorize, transfer
open $URL/                                # demo page
```

## 4. Put the live link in the README

Replace the placeholder link at the top of `README.md` with your
`https://ledgerd-xxxx.onrender.com/docs` URL and push.

## Free-tier behaviour (say this in interviews before anyone else does)

- **Render free web services sleep after 15 minutes without traffic.** The
  next request wakes the service, which takes up to about a minute, so the
  first request after a quiet period is slow. Later requests are fast.
- **Neon free databases suspend after 5 minutes idle** and wake on the next
  connection, which adds a moment to that first query. The app's startup
  connection retries (`DB_CONNECT_ATTEMPTS=10`, exponential backoff) cover
  the case where both wake up together.
- The demo is public, so `render.yaml` sets safeguards: at most 5 wallets
  per user and ₹1,00,000 of simulated deposits per user per 24 hours. Set
  `DEPOSITS_ENABLED=false` in Render's Environment tab to turn top-ups off
  entirely.
- One instance, 512 MB RAM, a fraction of a CPU: the load-test numbers in
  `loadtest/RESULTS.md` were measured on a laptop, **not** on Render.

## Rotating secrets

- `JWT_SECRET`: Render → Environment → edit → save. Every existing token
  becomes invalid (users log in again). Cursors are signed with a key
  derived from it, so outstanding `next_cursor` values become invalid too.
- Database password: reset it in Neon, update `DATABASE_URL` in Render.
