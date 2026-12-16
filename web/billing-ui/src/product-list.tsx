// ProductList sells the products the host's page carries: each one on sale,
// one buy button per price. The host's server decides what to sell (say from
// its gate's 402) and puts the products in its page; the browser never reads
// the catalog. The host decides what happens once it's paid.
import * as React from "react"
import { cn } from "cn"

import { RESET } from "#orck/account/format"
import { EmptyState } from "#orck/account/section"
import type { BillingAppearance } from "#orck/appearance"
import { BuyButton } from "#orck/buy-button"
import type {
  CheckoutSession,
  CreditBalance,
  CustomerDiscount,
  FixedPrice,
  Attribution,
  Product,
} from "#orck/client/types"
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "#orck/components/ui/card"
import { useMessages } from "#orck/i18n/context"
import { useOptionalBuyerPricingContext } from "#orck/react/hooks"
import { useScopeProps } from "#orck/scope-props"

const EMPTY_DISCOUNTS: readonly CustomerDiscount[] = []
const EMPTY_CREDIT_BALANCES: readonly CreditBalance[] = []

export interface ProductListProps {
  /**
   * What to sell, from the host's own server: the Go Client's ListProducts
   * (by product key or entitlement), their prices as a buyer sees them
   * (`billing.BuyerPrices`).
   */
  products: Product[]
  /** The checkout completed. The host's access gate decides entitlement. */
  onPaid: (session: CheckoutSession) => void
  /**
   * Buying needs a signed-in customer: called instead of the purchase when
   * `signedIn` is false or OpenRails answers 401.
   */
  onSignInRequired: () => void
  /** false when the host knows the visitor is signed out. */
  signedIn?: boolean
  /** Where a redirect PSP (Stripe's hosted page) returns the buyer: one of the app's return origins. */
  returnUrl?: string
  /** Where the host's page says the customer came from (utm_*, referrer). */
  attribution?: Attribution
  appearance?: BillingAppearance
  className?: string
}

export function ProductList({
  products: given,
  onPaid,
  onSignInRequired,
  signedIn,
  returnUrl,
  attribution,
  appearance,
  className,
}: ProductListProps) {
  const m = useMessages()
  const scope = useScopeProps(appearance)
  const buyerPricing = useOptionalBuyerPricingContext({ signedIn })
  const customerDiscounts = buyerPricing.discounts ?? EMPTY_DISCOUNTS
  const creditBalances = buyerPricing.creditBalances ?? EMPTY_CREDIT_BALANCES

  // A deposit's amount is chosen before purchase; ProductList sells the live
  // fixed prices prepared by the host (via billing.BuyerPrices).
  const products = given
    .filter((product) => !product.archived)
    .map((product) => ({
      product,
      prices: product.prices.filter(
        (p): p is FixedPrice =>
          p.kind === "fixed" && !p.archived && !p.fixed.customer_amount
      ),
    }))
    .filter((entry) => entry.prices.length > 0)

  let body: React.ReactNode
  if (products.length === 0) {
    body = <EmptyState title={m.t("products.empty")} />
  } else {
    body = products.map(({ product, prices }) => (
      <Card key={product.id} className="gap-4" data-testid="product">
        <CardHeader>
          <CardTitle role="heading" aria-level={2}>
            {product.display_name}
          </CardTitle>
          {product.description ? (
            <CardDescription>{product.description}</CardDescription>
          ) : null}
        </CardHeader>
        <CardContent className="flex flex-wrap gap-2">
          {prices.map((price) => (
            <BuyButton
              key={price.id}
              price={price}
              onPaid={onPaid}
              onSignInRequired={onSignInRequired}
              signedIn={signedIn}
              customerDiscounts={customerDiscounts}
              creditBalances={creditBalances}
              isCredit={Boolean(
                product.credit_grant?.amount ||
                  product.credit_grant?.from_payment
              )}
              returnUrl={returnUrl}
              attribution={attribution}
              appearance={appearance}
            />
          ))}
        </CardContent>
      </Card>
    ))
  }

  return (
    <div
      className={cn(scope.className, RESET, "grid gap-4", className)}
      data-orck-theme={scope["data-orck-theme"]}
      style={scope.style}
    >
      {body}
    </div>
  )
}
