import type { BillingUiMessageBundle } from "../i18n/messages"

export const es: BillingUiMessageBundle = {
  billingNotifications: {
    paymentMethodRequiredTitle: "Actualiza el método de pago",
    authenticationRequiredTitle: "Se requiere autenticar el pago",
    collectionStoppedTitle: "Pagos automáticos detenidos",

    paymentFailed: "Error de pago",
    membershipEnded: "La suscripción ha terminado",
    membershipDowngraded: "Membresía reducida",
    retryScheduled:
      "Cuando se creó este aviso, había otro intento de pago programado para {date}.",
    paymentMethodRequired:
      "Se necesitaba un nuevo método de pago antes de otro intento.",
    retryStopped: "No había más intentos de pago automáticos programados.",
    retryUnknown:
      "No había una fecha de reintento disponible al crear este aviso.",
    endedAt: "Tu acceso a la suscripción terminó el {date}.",
    ended: "Tu acceso a la suscripción ha terminado.",
    downgradedTo: "Tu membresía cambió de {from} a {to}.",
    downgraded: "La reducción programada de tu membresía se ha aplicado.",
    instructions: {
      update_payment_method:
        "Actualiza tu método de pago y consulta el estado actual en la página de facturación.",
      resubscribe:
        "Elige una membresía para recuperar el acceso. Consulta tu facturación antes de iniciar una nueva suscripción.",
      authenticate_payment:
        "Completa la autenticación del pago en la página de facturación.",
      contact_support: "Contacta con soporte para obtener ayuda con este pago.",
      manage_billing:
        "Abre la página de facturación para consultar el estado actual y los siguientes pasos.",
    },
    actions: {
      update_payment_method: "Actualizar método de pago",
      resubscribe: "Elegir membresía",
      authenticate_payment: "Completar autenticación",
      contact_support: "Contactar con soporte",
      manage_billing: "Ver facturación",
    },
  },

  common: {
    cancel: "Cancelar",
    close: "Cerrar",
    retry: "Reintentar",
    loading: "Cargando...",
    previous: "Anterior",
    next: "Siguiente",
    notAvailable: "—",
  },
  status: {
    active: "Activa",
    pending: "Pendiente",
    past_due: "Vencida",
    canceled: "Cancelada",
    ended: "Finalizada",
    cancel_scheduled: "Finaliza",
    unknown: "Desconocido",
    awaiting_method: "Actualiza tu tarjeta",
    unverified: "Verificando",
    succeeded: "Pagado",
    failed: "Fallido",
    refunded: "Reembolsado",
    partially_refunded: "Reembolso parcial",
    expired: "Caducada",
    expiring_soon: "Caduca pronto",
    needs_attention: "Revisar",
    default: "Predeterminada",
  },
  interval: {
    every: {
      hour: { one: "cada hora", other: "cada {count} horas" },
      day: { one: "cada día", other: "cada {count} días" },
      week: { one: "cada semana", other: "cada {count} semanas" },
    },
    per: {
      hour: { one: "/ hora", other: "/ {count} horas" },
      day: { one: "/ día", other: "/ {count} días" },
      week: { one: "/ semana", other: "/ {count} semanas" },
    },
    access: {
      hour: { one: "1 hora de acceso", other: "{count} horas de acceso" },
      day: { one: "1 día de acceso", other: "{count} días de acceso" },
      week: { one: "1 semana de acceso", other: "{count} semanas de acceso" },
    },
    duration: {
      hour: { one: "1 hora", other: "{count} horas" },
      day: { one: "1 día", other: "{count} días" },
      week: { one: "1 semana", other: "{count} semanas" },
    },
    once: "pago único",
    permanent: "Acceso sin vencimiento programado",
  },
  products: {
    empty: "Nada a la venta desbloquea esto",
    once: "{amount}",
    rent: "Alquilar {period}, {amount}",
    recurring: "{amount} {every}",
  },
  subscriptions: {
    title: "Suscripciones",
    description: "Tus planes y cuándo se renuevan.",
    empty: "Aún no tienes suscripciones",
    emptyDescription: "Los planes a los que te suscribas aparecerán aquí.",
    browsePlans: "Ver planes",
    fallbackName: "Suscripción",
    renews: "Se renueva el {date}",
    lastPayment: "Activa, último pago el {date}",
    endsOn: "Acceso hasta el {date}",
    noMorePayments: "No habrá más pagos",
    endedOn: "Finalizó el {date}",
    pastDue: "El pago falló. Actualiza tu tarjeta para mantener el acceso.",
    cancel: "Cancelar",
    cancelLabel: "Cancelar {name}",
    resume: "Reanudar",
    resumed: "Tu suscripción continuará.",
    manageAtProvider: "Gestionar",
    updating: "Actualizando...",
    paidWith: "{brand} •••• {last4}",
    wallet: "Billetera de Solana",
    changeCard: "Cambiar tarjeta",
    changeCardLabel: "Cambiar la tarjeta de {name}",
    changePlan: "Cambiar plan",
    changePlanLabel: "Cambiar el plan de {name}",
  },
  resume: {
    chooseCard: "Elige un método de pago",
    savedCardUnavailable:
      "Esta tarjeta guardada no está disponible. Elige otra tarjeta o añade una.",
    title: "¿Reanudar {name}?",
    description:
      "Tu suscripción se renueva el {date}: se cobrarán {price} a tu tarjeta entonces y en cada periodo de facturación hasta que la canceles.",
    descriptionNoDate:
      "Tu suscripción se renovará y se cobrará a tu tarjeta en cada periodo de facturación hasta que la canceles.",
    keepCanceled: "Mantener cancelada",
    confirm: "Reanudar suscripción",
  },
  changeCard: {
    title: "Pagar {name} con",
    description:
      "Las próximas renovaciones se cobrarán a la tarjeta seleccionada.",
    none: "Añade otra tarjeta en Métodos de pago para cambiarla.",
    confirm: "Usar esta tarjeta",
    current: "Actual",
    useDefault: "Tu tarjeta predeterminada ({card})",
    done: "Tarjeta de pago actualizada.",
  },
  changePlan: {
    title: "Cambiar {name}",
    description:
      "Una mejora empieza ahora; una reducción empieza en tu próxima renovación.",
    none: "Ahora mismo no hay otros planes a los que cambiar.",
    chargeNow: "{amount} ahora, luego {next} desde el {date}",
    chargeNowEstimate: "Unos {amount} ahora, luego {next} desde el {date}",
    atPeriodEnd: "Sin cargo ahora. Cambia el {date}, luego {next}",
    confirm: "Cambiar plan",
    signing: "Esperando a la billetera...",
    confirming: "Confirmando...",
    done: "Ya tienes {name}.",
    scheduled: "{name} empieza el {date}.",
    processing:
      "Cambio de plan enviado; se aplicará cuando tu proveedor lo confirme.",
    actionRequired: "Este cambio necesita otro paso. Inténtalo de nuevo.",
  },
  renewal: {
    title: "Renueva tu suscripción",
    description:
      "Tu suscripción ha terminado. Renueva tu plan para recuperar el acceso.",
    action: "Renovar ahora",
  },
  cancel: {
    title: "¿Cancelar {name}?",
    description:
      "Se detienen los pagos futuros. Conservas el acceso ya adquirido.",
    revokeOnChain:
      "Cancelar también en la cadena (requiere firma de la cartera y una comisión de red).",
    solanaDescription:
      "Tu cartera firma una cancelación en la cadena. Conservas el acceso ya adquirido.",
    keep: "Mantener suscripción",
    confirm: "Cancelar suscripción",
    confirmWallet: "Firmar con billetera",
    working: "Cancelando...",
    preparing: "Preparando la transacción...",
    signing: "Confirma en tu billetera...",
    confirming: "Registrando la cancelación...",
    done: "Cancelación solicitada.",
  },
  paymentMethods: {
    title: "Métodos de pago",
    description: "Tarjetas guardadas para tus suscripciones.",
    empty: "No hay tarjetas guardadas",
    emptyDescription: "Las tarjetas que guardes aparecerán aquí.",
    add: "Añadir tarjeta",
    addTitle: "Añadir una tarjeta",
    addDescription:
      "Los datos de la tarjeta van directamente al procesador de pagos; este sitio nunca los ve.",
    addDescriptionServer: "Los datos de la tarjeta se envían de forma segura al procesador de pagos.",
    save: "Guardar tarjeta",
    added: "Tarjeta guardada.",
    provider: "Proveedor de pago",
    saveNotice:
      "Las tarjetas que introduzcas se guardan en tu cuenta para pagos futuros.",
    unavailable:
      "La introducción segura de tarjetas no está disponible para este proveedor.",
    addUnavailable: "Por el momento no se pueden añadir tarjetas.",
    verificationPending:
      "La verificación de la tarjeta está pendiente. Revisa tus tarjetas guardadas antes de volver a intentarlo.",
    cardLabel: "{brand} •••• {last4}",
    fallbackBrand: "Tarjeta",
    expires: "Caduca {date}",
    usedBy: "Usada por {names}",
    makeDefault: "Usar como predeterminada",
    defaultUpdated: "Tarjeta predeterminada actualizada.",
    keepDefault: "Mantener {card} como mi tarjeta predeterminada",
    remove: "Eliminar",
    removeLabel: "Eliminar {label}",
    removeTitle: "¿Eliminar {label}?",
    removeDescription:
      "Una tarjeta que paga una suscripción activa debe sustituirse antes de eliminarla.",
    removeConfirm: "Eliminar tarjeta",
    removed: "Tarjeta eliminada.",
    removeFailed:
      "No se pudo confirmar la eliminación de la tarjeta. Inténtalo de nuevo.",
    inUse:
      "Esta tarjeta paga una suscripción activa. Cambia primero esa suscripción a otra tarjeta.",
    removePending:
      "La eliminación está pendiente. La tarjeta no se puede usar para hacer pagos.",
    removeNeedsSupport:
      "El equipo de soporte debe completar la eliminación. Ponte en contacto con soporte e indica la referencia {reference}.",
    retryRemoval: "Reintentar la eliminación",
    contactSupport: "Contactar con soporte",
  },
  purchase: {
    renews: "Se renueva {period}",
  },
  history: {
    title: "Historial de pagos",
    description: "Cargos y reembolsos de tu cuenta.",
    empty: "Aún no hay pagos",
    emptyDescription: "Los pagos completados aparecerán aquí.",
    date: "Fecha",
    item: "Concepto",
    subscription: "Suscripción",
    purchase: "Compra",
    method: "Método",
    status: "Estado",
    amount: "Importe",
    refund: "Reembolso",
    refundedAmount: "{amount} reembolsado",
    page: "Página {page}",
    rail: {
      card: "Tarjeta",
      solana: "Solana",
      ccbill: "Tarjeta",
      nmi: "Tarjeta",
      stripe: "Tarjeta",
    },
  },
  usage: {
    title: "Uso",
    description: "Lo que ha costado tu uso a lo largo del tiempo.",
    intervalLabel: "Intervalo",
    interval: {
      hour: "Por hora",
      day: "Diario",
      week: "Semanal",
      month: "Mensual",
    },
    timezone: "Zona horaria",
    total: "Total",
    requests: "Solicitudes",
    chart: "Gráfico de uso",
    discount: "Descuento por volumen",
    empty: "Sin uso en este periodo",
    emptyDescription: "El uso aparece aquí a medida que se registra.",
  },
  errors: {
    generic: "Algo salió mal. Inténtalo de nuevo.",
    network_error:
      "No se puede conectar con el servidor. Revisa tu conexión e inténtalo de nuevo.",
    server_unavailable:
      "El servidor no responde en este momento. Inténtalo de nuevo en unos instantes.",
    invalid_response: "El servidor envió una respuesta inesperada.",
    authentication_required: "Tu sesión caducó. Vuelve a iniciar sesión.",
    resource_access_denied: "No tienes acceso a esto.",
    resource_not_found: "Este elemento ya no existe.",
    resource_conflict:
      "Esto cambió mientras tanto. Actualiza e inténtalo de nuevo.",
    rate_limit_exceeded:
      "Demasiadas solicitudes. Espera un momento e inténtalo de nuevo.",
    provider_writes_disabled:
      "Los pagos están desactivados en este sitio por ahora.",
    service_unavailable:
      "La facturación no está disponible temporalmente. Inténtalo pronto.",
    internal_error: "Algo falló de nuestro lado. Inténtalo de nuevo.",
    card_declined: "La tarjeta fue rechazada.",
    ccbill_email_required:
      "Verifica tu correo electrónico para pagar con CCBill.",
    ccbill_username_required:
      "Elige un nombre de usuario para pagar con CCBill.",
    customer_email_required:
      "Verifica tu correo electrónico y elige un nombre de usuario para pagar con CCBill.",
    payment_provider_rejected: "El proveedor de pagos rechazó la solicitud.",
    provider_outcome_unknown:
      "No pudimos confirmar el resultado con el proveedor. Vuelve a comprobarlo en breve.",
    payment_in_progress: "Ya hay un pago en curso.",
    payment_method_delete_unsupported:
      "Esta tarjeta no se puede eliminar aquí. Contacta con soporte.",
    payment_method_delete_failed:
      "El proveedor no pudo eliminar esta tarjeta. Inténtalo más tarde.",
    customer_session_required: "Vuelve a iniciar sesión para hacer esto.",
    invoker_scoped_principal: "Esta cuenta no puede gestionar la facturación.",
    csrf_origin_denied: "La solicitud fue bloqueada. Recarga la página.",
    wallet_rejected: "Se rechazó la solicitud de la billetera.",
    wallet_no_signature: "La billetera no firmó la transacción.",
    subscription_change_in_flight:
      "Todavía se está procesando un cambio de plan de esta suscripción. Espera a que termine.",
    subscription_change_idempotency_conflict:
      "Ese cambio de plan ya se envió con otros datos. Inténtalo de nuevo.",
    subscription_change_already_scheduled:
      "Ya hay un cambio de plan programado para tu próxima renovación.",
    subscription_change_target_inactive: "Ese plan ya no está disponible.",
    subscription_not_active:
      "Solo una suscripción activa puede cambiar de plan.",
  },
  cart: {
    empty: "Tu carrito está vacío.",
    quantity: "Cantidad {quantity}",
    remove: "Eliminar",
    total: "Total",
    checkout: "Finalizar compra",
    emptyCart: "Vaciar carrito",
  },
  discount: {
    label: "Descuento",
    freeShipping: "Envío gratis",
    percentOff: "{percent} de descuento",
    free: "Gratis",
  },
  embeddedPayment: {
    title: "Pago",
    loading: "Cargando página de pago segura…",
    loadErrorTitle: "No se pudo cargar la página de pago segura.",
    loadErrorDescription: "Inténtalo de nuevo en un momento.",
  },
  cardForm: {
    setupAriaLabel: "Configuración segura de tarjeta",
    platformSetupAriaLabel: "Configuración segura de tarjeta de la plataforma",
    platformPaymentAriaLabel: "Pago seguro con tarjeta de la plataforma",
    fullNameLabel: "Nombre completo",
    countryLabel: "País o región",
    countryLabelOptional: "País o región (opcional)",
    selectCountry: "Seleccionar país",
    zipCode: "Código postal",
    postcode: "Código postal",
    postalCode: "Código postal",
    optionalField: "{label} (opcional)",
    cardNumber: "Número de tarjeta",
    expiry: "Caducidad",
    cvc: "CVC",
    processing: "Procesando…",
    securedBy: "Protegido por",
    saveOptIn:
      "Guardar los datos de pago en {merchant} para futuras compras",
    statementDescriptor:
      "El cargo aparecerá como «{descriptor}» en el extracto de tu tarjeta.",
    checkBillingDetails: "Revisa los datos de facturación",
    saveUnconfirmed:
      "No se confirmó el guardado de la tarjeta. Revisa tus tarjetas guardadas antes de intentarlo de nuevo.",
    entryIncomplete: "No se pudo completar el ingreso de la tarjeta.",
    platformLoadError: "No se pudo cargar la entrada segura de tarjeta.",
    retrySavingCard: "Reintentar guardar tarjeta",
    retryPayment: "Reintentar pago",
    platformSaveUnconfirmed:
      "No se confirmó el guardado de la tarjeta. Reintenta para comprobar la misma tarjeta.",
    platformPaymentUnconfirmed:
      "No se confirmó el resultado del pago. Reintenta para comprobar el mismo pago.",
    checkCardDetails: "Revisa los datos de tu tarjeta e inténtalo de nuevo.",
    validation: {
      fullNameRequired: "El nombre completo es obligatorio",
      fullNameTooLong: "El nombre completo es demasiado largo",
      selectCountry: "Selecciona un país",
      postalCodeTooLong: "El código postal es demasiado largo",
      fieldRequired: "{label} es obligatorio",
      invalidZipCode: "Introduce un código postal válido",
    },
  },
}
