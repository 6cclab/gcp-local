const functions = require('@google-cloud/functions-framework');
const {Storage} = require('@google-cloud/storage');

const storage = new Storage();

// An HTTP function.
functions.http('hello', (req, res) => {
  res.send(`${process.env.GREETING || 'Hello'}, ${req.query.name || 'world'}!`);
});

// Runs for each message published to the orders topic, and records the
// order in the bucket named by ORDERS_BUCKET.
functions.cloudEvent('recordOrder', async (event) => {
  const message = event.data.message;
  const order = Buffer.from(message.data, 'base64').toString();
  await storage
    .bucket(process.env.ORDERS_BUCKET)
    .file(`orders/${message.messageId}.json`)
    .save(order, {contentType: 'application/json'});
});
