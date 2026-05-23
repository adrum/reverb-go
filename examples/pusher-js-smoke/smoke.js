// pusher-js smoke test against a running reverb-go instance.
//
// Usage:
//   1. Start the server:
//        REVERB_APP_ID=local REVERB_APP_KEY=app-key REVERB_APP_SECRET=app-secret \
//          ./reverb --host 127.0.0.1 --port 8080
//   2. Install deps and run:
//        cd examples/pusher-js-smoke
//        npm install
//        node smoke.js
//
// Exits 0 if the full happy path completes within 5s, 1 otherwise.

const Pusher = require("pusher-js").Pusher || require("pusher-js");
const crypto = require("crypto");
const http = require("http");

const HOST = process.env.REVERB_HOST || "127.0.0.1";
const PORT = parseInt(process.env.REVERB_PORT || "8080", 10);
const APP_ID = process.env.REVERB_APP_ID || "local";
const KEY = process.env.REVERB_APP_KEY || "app-key";
const SECRET = process.env.REVERB_APP_SECRET || "app-secret";

// Sign a private/presence channel auth the same way Laravel's BroadcastController does.
function channelAuth(socketId, channelName, channelData) {
  let signed = `${socketId}:${channelName}`;
  if (channelData) signed += `:${channelData}`;
  const hmac = crypto.createHmac("sha256", SECRET).update(signed).digest("hex");
  return `${KEY}:${hmac}`;
}

// Sign and POST to /apps/{id}/events the way pusher-php-server does.
function publish(channel, event, data) {
  const body = JSON.stringify({ name: event, channels: [channel], data: JSON.stringify(data) });
  const ts = Math.floor(Date.now() / 1000);
  const bodyMd5 = crypto.createHash("md5").update(body).digest("hex");
  const qs = `auth_key=${KEY}&auth_timestamp=${ts}&auth_version=1.0&body_md5=${bodyMd5}`;
  const stringToSign = `POST\n/apps/${APP_ID}/events\n${qs}`;
  const sig = crypto.createHmac("sha256", SECRET).update(stringToSign).digest("hex");
  const path = `/apps/${APP_ID}/events?${qs}&auth_signature=${sig}`;

  return new Promise((resolve, reject) => {
    const req = http.request(
      { host: HOST, port: PORT, path, method: "POST", headers: { "Content-Type": "application/json" } },
      (res) => {
        if (res.statusCode === 200) resolve();
        else reject(new Error(`publish failed: ${res.statusCode}`));
        res.resume();
      },
    );
    req.on("error", reject);
    req.end(body);
  });
}

async function main() {
  const pusher = new Pusher(KEY, {
    wsHost: HOST,
    wsPort: PORT,
    forceTLS: false,
    enabledTransports: ["ws"],
    disableStats: true,
    cluster: "mt1",
    // pusher-js asks the user's "authorizer" to sign private/presence subs;
    // we sign locally since we own the secret in this smoke test.
    channelAuthorization: {
      customHandler: ({ socketId, channelName }, callback) => {
        const channelData =
          channelName.startsWith("presence-")
            ? JSON.stringify({ user_id: "alice", user_info: { name: "Alice" } })
            : undefined;
        callback(null, {
          auth: channelAuth(socketId, channelName, channelData),
          ...(channelData ? { channel_data: channelData } : {}),
        });
      },
    },
  });

  const watchdog = setTimeout(() => {
    console.error("timeout: smoke test did not complete in 5s");
    process.exit(1);
  }, 5000);

  const ok = {};

  // 1. public broadcast
  const pub = pusher.subscribe("public-room");
  pub.bind("new-message", (data) => {
    if (data.text === "hello") ok.public = true;
    maybeDone();
  });

  // 2. private broadcast
  const priv = pusher.subscribe("private-room");
  priv.bind("ping", (data) => {
    if (data.n === 1) ok.private = true;
    maybeDone();
  });

  // 3. presence subscribe (proves member auth + subscription_succeeded)
  const pres = pusher.subscribe("presence-room");
  pres.bind("pusher:subscription_succeeded", (members) => {
    if (members.count === 1 && members.me.id === "alice") ok.presence = true;
    maybeDone();
  });

  // Wait for all three subscriptions to settle before publishing.
  let subscribed = 0;
  for (const ch of [pub, priv, pres]) {
    ch.bind("pusher:subscription_succeeded", async () => {
      subscribed++;
      if (subscribed === 3) {
        await publish("public-room", "new-message", { text: "hello" });
        await publish("private-room", "ping", { n: 1 });
      }
    });
  }

  function maybeDone() {
    if (ok.public && ok.private && ok.presence) {
      clearTimeout(watchdog);
      console.log("OK: public ✓ private ✓ presence ✓");
      pusher.disconnect();
      process.exit(0);
    }
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
