# Deploy for free: Neon (database) + Render (API) + Vercel (web)

The web app (Vercel) sends every `/api/...` request to the API (Render). The API runs the database
migrations and creates the first sign-in on its first start, so there is no manual SQL step.

```
browser ──> https://<project>.vercel.app ──/api/*──> https://erp-application-backend.onrender.com ──> Neon Postgres
```

## Why the database is on Neon and not on Render

The ERP keeps tenants apart with PostgreSQL Row-Level Security. Its migrations must run as a login that
can bypass Row-Level Security (`BYPASSRLS`). Only a superuser can grant that.

- **Render Postgres**: the login is not a superuser and has no `BYPASSRLS`. A rehearsal with such a login
  stopped at migration 0027 with `query would be affected by row-level security policy`. Render's free
  database is also deleted 30 days after it is created.
- **Neon**: its default login (`neondb_owner`) has `CREATEROLE` and `BYPASSRLS`. The free plan does not
  expire (1 GB storage, 100 compute hours a month). The same rehearsal passed with such a login: the
  migrations ran, the first sign-in was made, and the background event dispatch worked.

## 1. Database on Neon

1. Sign up at <https://neon.tech> and create a project:
   - name `erp`
   - **Postgres 16** (the version the ERP is tested on)
   - region **AWS Asia Pacific (Singapore)**, close to Render's Singapore region
2. Open **Connect**. Pick database `neondb` and role `neondb_owner`, and turn **Connection pooling off**
   so you get the direct connection. Copy the connection string. It looks like:
   ```
   postgresql://neondb_owner:AbCd1234@ep-cool-name-123456.ap-southeast-1.aws.neon.tech/neondb?sslmode=require
   ```
   If it ends with `&channel_binding=require`, delete that part (keep `?sslmode=require`).
3. That string is **`ERP_DB_OWNER_URL`**.
4. Make **`ERP_DB_URL`** from it: replace `neondb_owner:<password>` with `erp_app:<a new password>`.
   - Use letters and digits only in the new password, so it needs no URL escaping.
   - Example: `postgresql://erp_app:Q7mX2pL9vR4tK8wZ@ep-cool-name-123456.ap-southeast-1.aws.neon.tech/neondb?sslmode=require`
   - The API creates the `erp_app` login on its first start and gives it this password.
   - The API itself always connects as `erp_app`, which Row-Level Security applies to.

## 2. Secrets to prepare

| Variable | Value |
|----------|-------|
| `ERP_MFA_KEYS` | `k1:` + 32 random bytes in base64 (see the commands below) |
| `ERP_ADMIN_EMAIL` | the email you will sign in with |
| `ERP_ADMIN_PASSWORD` | at least 10 characters |
| `ERP_JWT_SECRET` | Render generates it (Blueprint), or any random string of 32+ characters |

Make `ERP_MFA_KEYS` in **Git Bash**:
```bash
echo "k1:$(openssl rand -base64 32)"
```
or in **PowerShell**:
```powershell
$b = New-Object byte[] 32; [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($b); "k1:" + [Convert]::ToBase64String($b)
```
Keep this value safe: it encrypts the two-factor secrets, so changing it later breaks two-factor sign-in
for anyone who has set it up.

## 3. API on Render

**With the Blueprint** (uses `render.yaml` in this repository):

1. <https://dashboard.render.com> → **New** → **Blueprint**, then connect the GitHub repository
   `ERP-APPLICATION-BACKEND`.
2. Render reads `render.yaml` and asks for the values marked `sync: false`:
   - `ERP_DB_OWNER_URL`
   - `ERP_DB_URL`
   - `ERP_MFA_KEYS`
   - `ERP_ADMIN_EMAIL`
   - `ERP_ADMIN_PASSWORD`

   Paste them and press **Apply**.
3. Optional before Apply: edit the defaults in `render.yaml`. These are the company account `main`,
   company name `My Company`, currency `PKR` and time zone `Asia/Karachi`.
   - The currency is the company's base currency. Choose it before the first start: it cannot be
     changed later.

**Without the Blueprint**: **New** → **Web Service**, then pick the repository and set:

- **Language**: Docker
- **Instance type**: Free
- **Region**: Singapore
- **Health check path**: `/healthz`
- **Environment**: every variable in `render.yaml`, including the five secrets above

The first build takes 5–10 minutes. The deploy log should show:
```
"msg":"first sign-in checked","company_account":"main",...,"company_created":true,"operator_created":true
"msg":"api listening","addr":":10000","env":"production"
```
Then open `https://<your-service>.onrender.com/healthz`: it answers `{"status":"ok"}`.

**Write down the service URL.** If the name `erp-application-backend` was free, it is
`https://erp-application-backend.onrender.com`. If not, Render adds a suffix, and you must use the real
URL in step 4.

## 4. Web on Vercel

The web repository's `vercel.json` sends `/api/*` to `https://erp-application-backend.onrender.com`.
The browser only talks to Vercel, so no CORS setting is needed. If your Render URL is different, change
that one `destination` line in `vercel.json` and push.

1. <https://vercel.com> → **Add New** → **Project**, then import the GitHub repository `ERP-APPLICATION`.
2. Leave the settings as they are: `vercel.json` sets the install command, the build command and the
   output folder `dist/erp-web/browser`. Press **Deploy**.
3. Open `https://<project>.vercel.app` and sign in:
   - **Company account**: `main` (or your `ERP_ADMIN_TENANT`)
   - **Email / Password**: your `ERP_ADMIN_EMAIL` / `ERP_ADMIN_PASSWORD`

The same email and password also make a **platform operator** for the operator API
(`POST /api/v1/platform/auth/login`). Its first sign-in asks to set up an authenticator app.

## What the first sign-in seed does (ADR-0031)

On every start, right after the migrations, the API checks for the company account `ERP_ADMIN_TENANT`
and the operator `ERP_ADMIN_EMAIL`.

- **If one is missing**, the API creates it. A missing company account gets the HQ branch, the MAIN
  warehouse, the chart of accounts, a fiscal year, the default roles and an owner user who holds every
  permission.
- **If both exist**, nothing changes. A password you change in the app is never reset by the
  environment. After the first deploy you may delete `ERP_ADMIN_PASSWORD` from Render; if you do, also
  delete `ERP_ADMIN_EMAIL`, because the two must be set together.

## Limits of the free plans

- **The API sleeps.** Render stops a free service after 15 minutes without traffic, and the next request
  takes about a minute to wake it. Vercel waits up to 120 seconds, so the first sign-in after a pause is
  slow but works.
- **No background worker.** Free Render has no background workers, so `cmd/worker` does not run. Its
  scheduled jobs do not run either:
  - mail sending
  - nightly MRP
  - fiscal submissions
  - scheduled reports

  Events posted by documents are still dispatched, because the API process dispatches them itself.
- **Attachments do not last.** Uploaded files live in `/tmp` and are lost on every restart or deploy.
- **Neon limits.** The free compute sleeps after 5 minutes idle (the first query then takes about a
  second). Storage is capped at 1 GB.
- **Sign-in is limited per address.** Render hides the visitor's address, so every visitor counts as one
  caller. Sign-in and token refresh then share a budget of 10 a minute: fine for a few people, too tight
  for a whole team (KNOWN-ISSUES #25 has the fix).
- **Moving to production** needs a paid Render instance plus a worker service with the same environment
  and the command `/app/worker`, persistent storage for files, and a paid database plan with backups.
