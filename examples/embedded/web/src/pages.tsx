import { useEffect, useState } from "react"
import { Link, useLocation, useNavigate, useParams } from "react-router-dom"
import { OwnerSetup, SignInDialog } from "@openrails/auth-ui"
import { readSetupToken } from "@openrails/auth-ui/client"
import { useAuth } from "@openrails/auth-ui/react"
import { BuyButton, ProductList } from "@openrails/billing-ui"
import type { FixedPrice, Product } from "@openrails/billing-ui/client"

import { auth } from "./clients"

// A course as the app's API lists it: the host's own, priced by OpenRails
// (the server reads the catalog; the browser never does). A members-only one
// is sold with the membership's prices.
type Course = {
  slug: string
  title: string
  members_only: boolean
  owned: boolean
  product_key: string
  prices: FixedPrice[]
}

// StorePage lists the courses a page at a time: Watch for those the user
// owns, a BuyButton per price for the rest (the membership's, for a
// members-only video).
export function StorePage() {
  const navigate = useNavigate()
  const { signedIn } = useAuth()
  const [signingIn, setSigningIn] = useState(false)
  const [cursor, setCursor] = useState("0")
  const [pages, setPages] = useState<{ data: Course[]; next_cursor: string | null }[]>([])
  useEffect(() => {
    let current = true
    auth
      .authFetch(`/api/courses?cursor=${cursor}`)
      .then((res) => res.json())
      .then((page) => current && setPages((pages) => [...pages, page]))
    return () => {
      current = false
    }
  }, [cursor])
  const next = pages.at(-1)?.next_cursor
  return (
    <>
      {pages.flatMap((page) => page.data).map((course) => (
        <section key={course.slug}>
          <h2>{course.title}</h2>
          {course.members_only && <p>Members only</p>}
          {course.owned ? (
            <Link to={`/courses/${course.slug}`}>Watch</Link>
          ) : (
            course.prices.map((price) => (
              <BuyButton
                key={price.id}
                price={price}
                signedIn={signedIn}
                onSignInRequired={() => setSigningIn(true)}
                onPaid={() => navigate(`/courses/${course.slug}`)}
              />
            ))
          )}
        </section>
      ))}
      {next && <button onClick={() => setCursor(next)}>Load more</button>}
      <SignInDialog open={signingIn} onOpenChange={setSigningIn} />
    </>
  )
}

// CoursePage plays the course, if it's theirs.
export function CoursePage() {
  const { course = "" } = useParams()
  const navigate = useNavigate()
  const [videoURL, setVideoURL] = useState<string>()
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    auth.authFetch(`/api/courses/${course}`).then(async (res) => {
      switch (res.status) {
        case 200: // theirs: the server answers a short-lived video URL
          setVideoURL((await res.json()).video_url)
          break
        case 402: // not theirs yet: the server says where to buy it
          navigate((await res.json()).buy, { replace: true })
          break
        default: // unknown course, or the server is unavailable
          setFailed(true)
      }
    })
  }, [course, navigate])
  if (failed) return <p>Couldn't load this course.</p>
  if (!videoURL) return <p>Loading…</p>
  return <video src={videoURL} controls />
}

// CourseBuyPage asks the server which of its merchant's products on sale
// unlock the course (the course, the bundle, the membership); the answer
// carries them, and the page offers them. Paid, the buyer goes back to the
// course, which now lets them in.
export function CourseBuyPage() {
  const { course = "" } = useParams()
  const navigate = useNavigate()
  const { signedIn } = useAuth()
  const [signingIn, setSigningIn] = useState(false)
  const [products, setProducts] = useState<Product[]>()
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    auth.authFetch(`/api/courses/${course}`).then(async (res) => {
      switch (res.status) {
        case 200: // already theirs: back to it
          navigate(`/courses/${course}`, { replace: true })
          break
        case 402: // not theirs yet: the server answers the products that unlock it
          setProducts((await res.json()).products)
          break
        default: // unknown course, or the server is unavailable
          setFailed(true)
      }
    })
  }, [course, navigate])
  if (failed) return <p>Couldn't load this course.</p>
  if (!products) return <p>Loading…</p>
  return (
    <>
      <ProductList
        products={products}
        signedIn={signedIn}
        onSignInRequired={() => setSigningIn(true)}
        onPaid={() => navigate(`/courses/${course}`)}
      />
      <SignInDialog open={signingIn} onOpenChange={setSigningIn} />
    </>
  )
}

// SetupPage opens the first owner's setup link: while no account holds a
// root role, ak.Start logs a single-use /setup#token=… link at the issuer's
// origin. It creates the owner account and signs them in.
export function SetupPage() {
  const navigate = useNavigate()
  const { hash } = useLocation()
  return (
    <OwnerSetup
      token={readSetupToken(hash)}
      navigate={(to) => navigate(to, { replace: true })}
    />
  )
}
