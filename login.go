package main

// loginHTML is a plain HTML form, not the SPA shell — it needs to work with
// no JavaScript at all, since it's the one page you might land on with a
// broken or expired session. %s is the (optional) error banner.
const loginHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>grab</title>
<link rel="icon" href="/favicon.svg" type="image/svg+xml">
<link rel="stylesheet" href="/static/style.css">
</head>
<body>
<div class="wrap wrap-narrow">
  <div class="card login-card">
    <h1 class="title">grab</h1>
    <p class="tagline">YouTube video &amp; audio, to a file.</p>
    %s
    <form method="post" action="/auth/login">
      <input type="password" name="password" placeholder="Password" autofocus required>
      <button type="submit" class="primary">Sign in</button>
    </form>
  </div>
</div>
</body>
</html>`
