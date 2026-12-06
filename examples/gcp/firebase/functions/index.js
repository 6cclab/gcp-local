const { onRequest } = require("firebase-functions/v2/https");
const { onMessagePublished } = require("firebase-functions/v2/pubsub");
const { onSchedule } = require("firebase-functions/v2/scheduler");
const { onDocumentCreated } = require("firebase-functions/v2/firestore");
const { setGlobalOptions } = require("firebase-functions/v2");

setGlobalOptions({ region: "europe-west1" });

// An HTTP function anyone can call.
exports.hello = onRequest((req, res) => {
  res.send(`hello ${req.query.name || "world"}`);
});

// Runs for each message published to the orders topic.
exports.onOrder = onMessagePublished("orders", (event) => {
  console.log("order", event.data.message.json.id);
});

// Runs every day at 02:00 (UTC), through a Cloud Scheduler job.
exports.nightly = onSchedule("every day 02:00", async () => {
  console.log("nightly report");
});

// Runs for each new document in users.
exports.onUser = onDocumentCreated("users/{id}", (event) => {
  console.log("new user", event.params.id);
});

const legacy = require("firebase-functions/v1");
exports.legacy = legacy.region("europe-west1").https.onRequest((req, res) => {
  res.send(`legacy ${legacy.config().example?.greeting || "hello"}`);
});
