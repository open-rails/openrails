import * as React from "react"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { useAdminServices } from "#orck/admin/context"
import { useMerchantConfigEdits } from "#orck/admin/lib/capabilities"
import { Badge } from "#orck/admin/components/ui/badge"
import { Button } from "#orck/admin/components/ui/button"
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "#orck/admin/components/ui/dialog"
import { Input } from "#orck/admin/components/ui/input"
import { Label } from "#orck/admin/components/ui/label"
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "#orck/admin/components/ui/table"
import { DIALOG_FORM } from "#orck/admin/lib/dialog-width"
import { formatDate } from "#orck/admin/lib/format"
import {
  credentialLabel,
  environmentLabel,
  toneClass,
  type Tone,
} from "#orck/admin/lib/psp-words"
import type { Custodian } from "#orck/client/generated/wire"

// vaultStatus is what the vault's configuration lets it do.
function vaultStatus(vault: Custodian): { label: string; tone: Tone } {
  if (vault.archived) return { label: "Archived", tone: "muted" }
  const missing = Object.values(vault.credentials ?? {}).some(
    (c) => c.required && !c.configured
  )
  if (missing) return { label: "Not configured", tone: "held" }
  return { label: "Active", tone: "settled" }
}

// Custody and charging remain independent choices. Selecting a new-card vault
// never rewrites the saved instrument or mandate on an existing subscription.
export function CustodySettings() {
  const services = useAdminServices()
  const client = useQueryClient()
  const edits = useMerchantConfigEdits()
  const configuration = useQuery(services.adminQueries.merchantConfiguration())
  const psps = useQuery(services.adminQueries.psps())
  const key = [...services.queryKeys.settings(), "custodians"]
  const custodians = useQuery({
    queryKey: key,
    queryFn: ({ signal }) => services.listCustodians(signal),
  })
  const [editing, setEditing] = React.useState<Custodian | "new" | null>(null)
  const [merchant] = React.useState(() => services.selectedMerchant())
  const refresh = () =>
    client.invalidateQueries({ queryKey: services.queryKeys.settings() })
  const update = useMutation({
    mutationFn: async ({ psp, custody }: { psp: string; custody: string }) => {
      if (merchant !== services.selectedMerchant())
        throw new Error("Merchant changed; reopen settings")
      const current = psps.data?.data.find((p) => p.id === psp)
      if (!current) throw new Error("PSP is no longer available")
      return services.updatePSP(psp, {
        expected_revision: current.revision,
        custodian: custody,
      })
    },
    onSuccess: refresh,
    onError: (error) => services.toastApiError(error, "Change card custody"),
  })
  const routing = useMutation({
    mutationFn: async (form: FormData) => {
      if (!configuration.data || merchant !== services.selectedMerchant())
        throw new Error("Merchant changed; reopen settings")
      return services.updateMerchantConfiguration({
        expected_revision: configuration.data.revision,
        card_vault: String(form.get("card_vault") ?? ""),
        charge_psps: form.getAll("charge_psps").map(String),
      })
    },
    onSuccess: refresh,
    onError: (error) => services.toastApiError(error, "Save card routing"),
  })
  if (!configuration.data || !psps.data || !custodians.data) return null
  const active = psps.data.data.filter(
    (p) => !p.archived && (p.rail === "nmi" || p.rail === "stripe")
  )
  return (
    <section className="grid gap-5" aria-label="Card vaults">
      <div>
        <h2 className="text-base font-semibold">Card vaults</h2>
        <p className="text-sm text-muted-foreground">
          Choose where new cards are stored and which accounts charge them.
          Existing cards and subscriptions keep their accepted custody.
        </p>
      </div>
      {custodians.data.data.length > 0 && (
        <Table>
          <TableHeader>
            <TableRow className="hover:bg-transparent">
              {["Vault", "Environment", "Credentials", "Status", ""].map(
                (h, i) => (
                  <TableHead key={i} className="text-muted-foreground">
                    {h}
                  </TableHead>
                )
              )}
            </TableRow>
          </TableHeader>
          <TableBody>
            {custodians.data.data.map((vault) => {
              const status = vaultStatus(vault)
              return (
                <TableRow key={vault.key} data-vault={vault.key}>
                  <TableCell className="py-3">
                    <span className="block font-medium">{vault.key}</span>
                    <span className="block text-xs text-muted-foreground">
                      Basis Theory · Tenant {vault.account_id}
                    </span>
                  </TableCell>
                  <TableCell className="py-3">
                    {environmentLabel(vault.environment)}
                  </TableCell>
                  <TableCell className="py-3">
                    <span className="flex flex-wrap gap-1">
                      {Object.entries(vault.credentials ?? {}).map(
                        ([name, c]) => (
                          <Badge
                            key={name}
                            variant="secondary"
                            className={
                              c.configured ? "" : "bg-held-surface text-held"
                            }
                          >
                            {credentialLabel(name)}:{" "}
                            {c.configured ? "Set" : "Not set"}
                          </Badge>
                        )
                      )}
                    </span>
                  </TableCell>
                  <TableCell className="py-3">
                    <Badge variant="secondary" className={toneClass[status.tone]}>
                      {status.label}
                    </Badge>
                  </TableCell>
                  <TableCell className="py-3 text-right">
                    {edits && !vault.archived && (
                      <Button
                        size="sm"
                        variant="outline"
                        onClick={() => setEditing(vault)}
                      >
                        Edit
                      </Button>
                    )}
                  </TableCell>
                </TableRow>
              )
            })}
          </TableBody>
        </Table>
      )}
      {edits && (
        <Button
          className="justify-self-start"
          variant="outline"
          onClick={() => setEditing("new")}
        >
          Add Basis Theory vault
        </Button>
      )}
      {editing && (
        <CustodianDialog
          key={editing === "new" ? "new" : `${editing.key}:${editing.revision}`}
          current={editing === "new" ? undefined : editing}
          close={() => setEditing(null)}
          saved={refresh}
        />
      )}
      {active
        .filter((p) => p.rail === "nmi")
        .map((psp) => (
          <Label key={psp.id} className="grid gap-2">
            {psp.key}: card storage
            <select
              className="rounded border bg-background p-2"
              aria-label={`${psp.key} card storage`}
              disabled={!edits || update.isPending}
              value={psp.custodian ?? ""}
              onChange={(e) =>
                update.mutate({ psp: psp.id, custody: e.target.value })
              }
            >
              <option value="">NMI customer vault</option>
              {custodians.data.data
                .filter((v) => !v.archived && v.environment === psp.environment)
                .map((v) => (
                  <option key={v.key} value={v.key}>
                    {v.key} · Basis Theory
                  </option>
                ))}
            </select>
          </Label>
        ))}
      <form
        key={`routing:${configuration.data.revision}`}
        className="grid gap-3"
        onSubmit={(e) => {
          e.preventDefault()
          routing.mutate(new FormData(e.currentTarget))
        }}
      >
        <Label className="grid gap-2">
          Vault for new cards
          <select
            name="card_vault"
            className="rounded border bg-background p-2"
            defaultValue={configuration.data.card_vault ?? ""}
            disabled={!edits}
          >
            <option value="">No card vault selected</option>
            {configuration.data.platform_vault.available && (
              <option value="platform">
                Hosted vault · isolated to this merchant
              </option>
            )}
            {active.map((p) => (
              <option key={p.id} value={p.key}>
                {p.key} ·{" "}
                {p.custodian
                  ? "Basis Theory"
                  : p.rail === "stripe"
                    ? "Stripe"
                    : "NMI customer vault"}
              </option>
            ))}
          </select>
        </Label>
        <fieldset className="grid gap-2" disabled={!edits}>
          <legend className="mb-2 font-medium">Charge PSPs</legend>
          <p className="text-sm text-muted-foreground">
            Select the accounts allowed for new charges. With none selected,
            routing considers all eligible accounts.
          </p>
          {active.map((p) => (
            <Label key={p.id} className="flex gap-2">
              <input
                type="checkbox"
                name="charge_psps"
                value={p.key}
                defaultChecked={
                  configuration.data?.charge_psps?.includes(p.key) ?? false
                }
              />
              {p.key}
            </Label>
          ))}
        </fieldset>
        {edits && (
          <Button
            className="justify-self-start"
            disabled={routing.isPending}
            type="submit"
          >
            Save card routing
          </Button>
        )}
      </form>
    </section>
  )
}

// CustodianDialog adds or edits a Basis Theory vault as a PSP is edited: its
// identity entered on add and fixed after, its public key shown and editable,
// its private key write-only. Basis Theory checks a new key before anything
// is saved, so one it refuses changes nothing.
function CustodianDialog({
  current,
  close,
  saved,
}: {
  current?: Custodian
  close: () => void
  saved: () => Promise<unknown>
}) {
  const services = useAdminServices()
  const [merchant] = React.useState(() => services.selectedMerchant())
  const apiKey = current?.credentials?.api_key
  const mutation = useMutation({
    mutationFn: async (form: FormData) => {
      if (merchant !== services.selectedMerchant())
        throw new Error("Merchant changed; reopen this form")
      const secret = String(form.get("private_key") ?? "").trim()
      return services.putCustodian(
        current?.key ?? String(form.get("key") ?? "").trim(),
        {
          expected_revision: current?.revision ?? 0,
          kind: "basis_theory",
          environment:
            current?.environment ??
            (String(
              form.get("environment") ?? "test"
            ) as Custodian["environment"]),
          account_id:
            current?.account_id ?? String(form.get("account_id") ?? "").trim(),
          settings: {
            ...(current?.settings ?? {}),
            public_api_key: String(form.get("public_key") ?? "").trim(),
          },
          ...(secret ? { credentials: { api_key: secret } } : {}),
        }
      )
    },
    onSuccess: async () => {
      services.toast.success(current ? `${current.key} saved` : "Vault added")
      await saved()
      close()
    },
    onError: (error) => services.toastApiError(error, "Save vault"),
  })
  return (
    <Dialog open onOpenChange={(open) => !open && !mutation.isPending && close()}>
      <DialogContent className={DIALOG_FORM}>
        <DialogHeader>
          <DialogTitle>
            {current ? `Edit ${current.key}` : "Add Basis Theory vault"}
          </DialogTitle>
          <DialogDescription>
            A new key is checked with Basis Theory before anything is saved; if
            the check fails, nothing changes.
          </DialogDescription>
        </DialogHeader>
        <form
          id="custodian-form"
          className="grid gap-4"
          onSubmit={(e) => {
            e.preventDefault()
            mutation.mutate(new FormData(e.currentTarget))
          }}
        >
          {current ? (
            <section className="grid gap-2" data-testid="vault-identity">
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 text-sm">
                <dt className="text-muted-foreground">Vault key</dt>
                <dd className="font-mono">{current.key}</dd>
                <dt className="text-muted-foreground">Environment</dt>
                <dd>{environmentLabel(current.environment)}</dd>
                <dt className="text-muted-foreground">Basis Theory tenant ID</dt>
                <dd className="font-mono break-all">{current.account_id}</dd>
              </dl>
              <p className="text-xs text-muted-foreground">
                To use a different tenant, add a new vault.
              </p>
            </section>
          ) : (
            <>
              <Label className="grid gap-1">
                Vault key
                <Input name="key" required pattern="[a-z0-9_-]{1,63}" />
              </Label>
              <Label className="grid gap-1">
                Environment
                <select
                  name="environment"
                  className="rounded border bg-background p-2"
                >
                  <option value="test">Test</option>
                  <option value="live">Live</option>
                </select>
              </Label>
              <Label className="grid gap-1">
                Basis Theory tenant ID
                <Input name="account_id" required />
              </Label>
            </>
          )}
          <Label className="grid gap-1">
            Public collection key
            <Input
              name="public_key"
              required
              defaultValue={String(current?.settings?.public_api_key ?? "")}
            />
          </Label>
          <Label className="grid gap-1">
            Private API key
            <span className="text-xs font-normal text-muted-foreground">
              {apiKey?.configured ? "Set" : "Not set"}
              {apiKey?.validated_at &&
                `; Basis Theory last accepted it ${formatDate(apiKey.validated_at)}`}
            </span>
            <Input
              type="password"
              name="private_key"
              autoComplete="new-password"
              placeholder={apiKey?.configured ? "Leave blank to keep" : ""}
              required={!apiKey?.configured}
            />
          </Label>
          <p className="text-xs text-muted-foreground">
            Use a key that can read its application, manage the merchant’s card
            tokens and invoke the proxy. Saved values are never shown.
          </p>
        </form>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={close}>
            Cancel
          </Button>
          <Button
            type="submit"
            form="custodian-form"
            disabled={mutation.isPending}
          >
            {mutation.isPending ? "Checking…" : "Save"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
