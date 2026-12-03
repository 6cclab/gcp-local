const functions = require('@google-cloud/functions-framework');
const { Firestore } = require('@google-cloud/firestore');

// FIRESTORE_EMULATOR_HOST, set by local-stack, points the client at it.
const db = new Firestore();

// Runs for each new document in orders: writes receipts/{orderId}. The
// event's document attribute names the order (orders/{orderId}).
functions.cloudEvent('onOrderCreated', async (event) => {
  const order = await db.doc(event.document).get();
  const settings = await db.doc('config/settings').get();
  await db.collection('receipts').doc(order.id).set({
    order: event.document,
    total: order.get('total'),
    currency: settings.get('currency'),
  });
});
