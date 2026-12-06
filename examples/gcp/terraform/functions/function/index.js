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
  // A structured log line: Cloud Logging reads severity and message from it.
  console.log(JSON.stringify({severity: 'NOTICE', message: 'order recorded', messageId: message.messageId}));
});

// Runs for each new object in the orders bucket, and writes an audit entry
// for it to the bucket named by AUDIT_BUCKET.
functions.cloudEvent('auditOrder', async (event) => {
  const object = event.data;
  await storage
    .bucket(process.env.AUDIT_BUCKET)
    .file(`audit/${object.name}`)
    .save(JSON.stringify({bucket: object.bucket, name: object.name, size: object.size}), {
      contentType: 'application/json',
    });
});

functions.cloudEvent('onDocument', event => {
  console.log(JSON.stringify({message: 'order document written', subject: event.subject}));
});
