import assert from "node:assert/strict"
import test from "node:test"

import {
  BillingError,
  captureOfferFromUrl,
  claimPendingOffer,
  clearPendingOffer,
  readPendingOffer,
  savePendingOffer,
} from "../dist/client.js"

function memoryStorage() {
  const map = new Map()
  return {
    getItem(key) {
      return map.has(key) ? map.get(key) : null
    },
    setItem(key, value) {
      map.set(key, String(value))
    },
    removeItem(key) {
      map.delete(key)
    },
  }
}

test("savePendingOffer, readPendingOffer, and clearPendingOffer manage TTL cleanly", () => {
  const storage = memoryStorage()
  let now = Date.parse("2026-12-07T00:00:00.000Z")
  const opts = { storage, cookieName: "", now: () => now, ttlMs: 60_000 }

  assert.equal(savePendingOffer("   ", opts), null)
  assert.equal(savePendingOffer("bad code with spaces", opts), null)

  const saved = savePendingOffer("VIP-2026", opts)
  assert.ok(saved)
  assert.equal(saved.code, "VIP-2026")
  assert.equal(saved.capturedAt, "2026-12-07T00:00:00.000Z")
  assert.equal(saved.expiresAt, "2026-12-07T00:01:00.000Z")

  assert.deepEqual(readPendingOffer(opts), saved)

  // Advance past TTL: read returns null and clears storage.
  now += 60_001
  assert.equal(readPendingOffer(opts), null)
  assert.equal(storage.getItem("openrails:pending_offer"), null)

  // Manual clear removes unexpired offer.
  savePendingOffer("KEEP_ME", opts)
  assert.equal(readPendingOffer(opts)?.code, "KEEP_ME")
  clearPendingOffer(opts)
  assert.equal(readPendingOffer(opts), null)
})

test("captureOfferFromUrl reads ?offer= and custom query params", () => {
  const storage = memoryStorage()
  const opts = { storage, cookieName: "", now: () => Date.parse("2026-12-07T00:00:00.000Z") }

  const none = captureOfferFromUrl("https://shop.example/pricing", opts)
  assert.equal(none, null)

  const captured = captureOfferFromUrl(
    "https://shop.example/signup?utm_source=yt&offer=CREATOR_20",
    opts
  )
  assert.equal(captured?.code, "CREATOR_20")
  assert.equal(readPendingOffer(opts)?.code, "CREATOR_20")

  const custom = captureOfferFromUrl(
    "https://shop.example/?promo=FREE_SHIP",
    { ...opts, paramName: "promo" }
  )
  assert.equal(custom?.code, "FREE_SHIP")
})

test("claimPendingOffer clears on success and permanent errors, preserves on transient errors", async () => {
  const storage = memoryStorage()
  const opts = { storage, cookieName: "", now: () => Date.parse("2026-12-07T00:00:00.000Z") }

  // No pending offer -> null without calling client.
  let called = 0
  const none = await claimPendingOffer(
    {
      async claimDiscount() {
        called++
        throw new Error("should not be called")
      },
    },
    opts
  )
  assert.equal(none, null)
  assert.equal(called, 0)

  // Successful claim clears stored offer.
  savePendingOffer("WELCOME20", opts)
  const expected = { id: "cdi_123", status: "active" }
  const claimed = await claimPendingOffer(
    {
      async claimDiscount(code) {
        assert.equal(code, "WELCOME20")
        return expected
      },
    },
    opts
  )
  assert.equal(claimed, expected)
  assert.equal(readPendingOffer(opts), null)

  // Permanent BillingError (e.g. discount_expired) clears stored offer and rethrows.
  savePendingOffer("EXPIRED20", opts)
  await assert.rejects(
    () =>
      claimPendingOffer(
        {
          async claimDiscount() {
            throw new BillingError(400, {
              type: "invalid_request_error",
              code: "discount_expired",
              message: "Discount has expired.",
            })
          },
        },
        opts
      ),
    (err) => err instanceof BillingError && err.code === "discount_expired"
  )
  assert.equal(readPendingOffer(opts), null)

  // Transient 503 error preserves stored offer for retry on next load.
  savePendingOffer("RETRY_ME", opts)
  await assert.rejects(
    () =>
      claimPendingOffer(
        {
          async claimDiscount() {
            throw new BillingError(503, {
              type: "api_error",
              code: "service_unavailable",
              message: "Try again shortly.",
            })
          },
        },
        opts
      ),
    (err) => err instanceof BillingError && err.code === "service_unavailable"
  )
  assert.equal(readPendingOffer(opts)?.code, "RETRY_ME")
})

test("readPendingOffer tolerates throwing document.cookie getter in sandboxed contexts", () => {
  const prevDescriptor = Object.getOwnPropertyDescriptor(globalThis, "document")
  Object.defineProperty(globalThis, "document", {
    configurable: true,
    value: {
      get cookie() {
        throw new Error("SecurityError: cookie access denied")
      },
      set cookie(_value) {
        throw new Error("SecurityError: cookie access denied")
      },
    },
  })
  try {
    const opts = {
      storage: null,
      now: () => Date.parse("2026-12-07T00:00:00.000Z"),
    }
    assert.equal(readPendingOffer(opts), null)
    const saved = savePendingOffer("SANDBOX10", opts)
    assert.equal(saved?.code, "SANDBOX10")
    assert.equal(readPendingOffer(opts), null)
  } finally {
    if (prevDescriptor) {
      Object.defineProperty(globalThis, "document", prevDescriptor)
    } else {
      delete globalThis.document
    }
  }
})

test("claimPendingOffer does not clear a newer offer captured while claim is in flight", async () => {
  const storage = memoryStorage()
  const opts = {
    storage,
    cookieName: "",
    now: () => Date.parse("2026-12-07T00:00:00.000Z"),
  }

  // Newer offer captured while first claim succeeds -> preserve newer offer.
  savePendingOffer("FIRST_OFFER", opts)
  const expected = { id: "cdi_first", status: "active" }
  const claimed = await claimPendingOffer(
    {
      async claimDiscount(code) {
        assert.equal(code, "FIRST_OFFER")
        savePendingOffer("SECOND_OFFER", opts)
        return expected
      },
    },
    opts
  )
  assert.equal(claimed, expected)
  assert.equal(readPendingOffer(opts)?.code, "SECOND_OFFER")

  // Newer offer captured while claim fails permanently -> preserve newer offer.
  savePendingOffer("EXPIRED_OLD", opts)
  await assert.rejects(
    () =>
      claimPendingOffer(
        {
          async claimDiscount(code) {
            assert.equal(code, "EXPIRED_OLD")
            savePendingOffer("FRESH_NEW", opts)
            throw new BillingError(400, {
              type: "invalid_request_error",
              code: "discount_expired",
              message: "Discount has expired.",
            })
          },
        },
        opts
      ),
    (err) => err instanceof BillingError && err.code === "discount_expired"
  )
  assert.equal(readPendingOffer(opts)?.code, "FRESH_NEW")
})
