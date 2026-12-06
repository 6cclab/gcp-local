import { Button } from "@/components/ui/button";
import { Card, CardAction, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { gcp, useFetch } from "../api";

interface SpendRow {
  project: string;
  service: string;
  serviceName: string;
  cost: number;
}

const dollars = new Intl.NumberFormat("en-US", { style: "currency", currency: "USD", maximumFractionDigits: 6 });

export function BillingSpend() {
  const spend = useFetch(() => gcp<SpendRow[]>("billing", "/_gcp-local/billing/spend"), []);
  return (
    <Card>
      <CardHeader>
        <CardTitle>Estimated spend</CardTitle>
        <CardAction>
          <Button onClick={spend.reload}>Refresh spend</Button>
        </CardAction>
      </CardHeader>
      {spend.error && <Empty tone="error" className="p-0" role={undefined}>{spend.error}</Empty>}
      {spend.loading && !spend.data && <Empty className="p-0 text-base">Loading spend…</Empty>}
      {spend.data && (spend.data.length === 0 ? <Empty className="p-0 text-base">No spend recorded.</Empty> : (
        <table aria-label="Estimated spend" className="w-full text-left">
          <thead><tr><th>Project</th><th>Service</th><th>Recorded cost (USD)</th></tr></thead>
          <tbody>
            {spend.data.map((row) => (
              <tr key={JSON.stringify([row.project, row.service])}>
                <td>{row.project}</td><td>{row.serviceName}</td><td>{dollars.format(row.cost)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      ))}
    </Card>
  );
}
