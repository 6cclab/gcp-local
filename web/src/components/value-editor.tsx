// A stored value (a secret, a parameter) read on request and replaced with a
// new one. What differs between stores is how the value is read and written.

import { DownloadIcon, UploadIcon } from "lucide-react";
import { useId, useState } from "react";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Textarea } from "@/components/ui/textarea";
import { attempt } from "@/lib/run";
import { notify } from "@/ui";

export function ValueEditor({ read, write, valueLabel, savedMessage }: {
  /** The current value, as text. */
  read: () => Promise<string>;
  /** Stores a new value. */
  write: (value: string) => Promise<void>;
  /** The accessible name of the value once it's shown: "Secret value". */
  valueLabel: string;
  /** The toast after a save. */
  savedMessage: string;
}) {
  const [value, setValue] = useState<string | null>(null);
  const [next, setNext] = useState("");
  const id = useId();
  const get = async () => {
    const out = await attempt(read);
    if (out !== undefined) setValue(out);
  };
  const put = async () => {
    const saved = await attempt(async () => {
      await write(next);
      return true;
    });
    if (saved) {
      notify(savedMessage);
      setNext("");
      setValue(null);
    }
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Value</CardTitle>
        <CardAction>
          <Button onClick={get}>
            Get value
            <DownloadIcon data-icon="inline-end" />
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          {value !== null && <pre aria-label={valueLabel} className="my-[1em] overflow-hidden px-4 py-3 font-mono text-sm/5 whitespace-pre-wrap text-muted-foreground [overflow-wrap:anywhere]">{value}</pre>}
          <Field>
            <FieldLabel htmlFor={id}>new value</FieldLabel>
            <Textarea id={id} rows={3} value={next} onChange={(e) => setNext(e.target.value)} />
          </Field>
          <Button variant="default" size="block" disabled={next === ""} onClick={put}>
            Save value
            <UploadIcon data-icon="inline-end" />
          </Button>
        </FieldGroup>
      </CardContent>
    </Card>
  );
}
