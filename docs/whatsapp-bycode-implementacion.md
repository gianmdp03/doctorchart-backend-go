# WhatsApp en Bycode — traspaso para el chat de implementación

## Mandato

Implementar una integración de **WhatsApp Business Cloud API directa con Meta**, compartida por Bycode, DoctorChart, Pointly y futuras aplicaciones. Cada comercio vincula el número propio que quiera usar y los mensajes salen desde ese número. El cliente configura su medio de pago en Meta y **Meta le factura el consumo directamente**. La primera entrega incluye la administración central de la conexión y un caso funcional de envío en cada producto.

Este documento es la referencia para el chat que implemente la fase. El alcance autorizado para este traspaso es exclusivamente WhatsApp. Las decisiones sobre saldo prepago, paquetes y cobro por transferencia se discutieron y se postergaron. La auditoría general de turnos, Google Meet, historia clínica y otros cambios de producto quedan para sus fases respectivas.

## 1. Decisiones del propietario

| Tema | Decisión |
| --- | --- |
| Proveedor | Meta Cloud API directa, con una app de Meta de Bycode. |
| Remitente | Número elegido por el comercio. Puede usar un número existente que Meta permita conectar o uno dedicado a avisos. |
| Pago | El cliente registra su tarjeta o el medio que Meta habilite en su cuenta. Meta cobra directamente al cliente. |
| Cliente sin medio válido | WhatsApp queda pendiente o deshabilitado para esa cuenta. El correo sigue su flujo habitual. |
| Administración | Una administración central de Bycode. El cliente puede abrirla desde Bycode, DoctorChart o Pointly con su sesión y volver a la aplicación de origen. |
| Acceso compartido | Una vinculación por cuenta comercial para esta entrega. Las aplicaciones autorizadas para esa misma cuenta pueden usar su número. |
| DoctorChart | Recordatorio de un turno confirmado. |
| Pointly | Aviso de reactivación para **Clientes inactivos**, partiendo de la acción manual que ya existe. |

**Implicación comercial.** La sección en Planes se llama **WhatsApp**, con el estado de conexión y pago. El consumo reportado puede mostrarse en cantidades por aplicación. En el modelo de pago directo no hay saldo de Bycode ni cantidad de mensajes por comprar. El precio, el cobro y la factura corresponden a Meta. Los términos de Meta contemplan débito y crédito. La aceptación de una tarjeta concreta se verifica en el perfil de facturación de ese comercio.

**Distinción de identidades.** El número vinculado es el remitente del comercio. El teléfono del paciente o cliente es el destinatario. Tener un teléfono guardado aporta un dato de contacto. Para enviar se requiere además la preferencia o autorización pertinente.

## 2. Repositorios y puntos de partida

El conjunto de repositorios está en `D:/Documentos/GitHub`. Revisar cada repositorio principal y sus instrucciones locales antes de editar. La tabla describe el reparto acordado y los puntos útiles para comprobar el código vigente al comenzar.

| Repo | Responsabilidad en esta fase | Referencias |
| --- | --- | --- |
| `bycode-backend-go` | Dueño de la vinculación, las credenciales, el acceso por cuenta comercial, la configuración de plantillas y el registro durable de envíos y eventos. Ejecuta las llamadas a Meta. Usar el modelo de identidad del ecosistema. | `internal/billing/http.go`, `internal/billing/doctorchart_entitlements.go` y código de identidad/cuenta que usen los flujos actuales. |
| `api-ai-gateway-go` | Puerta común para gestión, envíos y webhook de Meta. Aplica autenticación, límites y ruteo. Bycode verifica también la autorización de la operación sobre la cuenta y valida las notificaciones del proveedor en el punto de procesamiento. | `auth.go`, `main.go` y pruebas de gateway. |
| `bycode-frontend` | Administración central en **Planes → WhatsApp**. Inicio del alta, número vinculado, estado de conexión y de pago, acciones de reparación y retorno a la app de origen. | `src/app/components/plans/plans.component.ts` y flujo de cuenta compartida vigente. |
| `doctorchart-backend-go` | Decide cuándo corresponde un recordatorio. Usa el flujo de turnos y las comprobaciones de vigencia existentes para solicitar el WhatsApp a Bycode. | `internal/notifications/notifications.go`, `internal/notifications/worker.go`, `internal/clinics/notification_test.go`. |
| `doctorchart-frontend` | Acceso desde DoctorChart a la administración de Bycode y captura de la preferencia del paciente donde corresponda. | Portal público de turnos y recorridos de reserva manual/secretaría en `src/app/features/appointments` y `src/app/features/calendar`. |
| `pointly-backend-go` | Autoriza al operador para el comercio y el destinatario, comprueba que corresponda la acción de reactivación y solicita el envío a Bycode. | `internal/pointly/routes.go`, `accounts.go`, `company_clients.go`, `company_emails.go` y `jobs.go`. |
| `pointly-frontend` | Acceso a la administración central y acción de envío desde **Clientes inactivos**, con vista previa y confirmación. | `src/app/pages/company-detail/components/tab-inactive-clients/` y `src/app/pages/company-detail/components/modals/whatsapp-retention-modal/`. |

El gateway presenta una API común a los consumidores. El backend de Bycode posee el estado durable y realiza la integración con Meta. Esta división evita que la base y el ciclo de vida de WhatsApp queden ligados a un producto particular. El servicio compartido de imágenes y correo conserva su función. Revisar Pointly Mobile si el mismo flujo se expone allí y documentar el impacto comprobado. Esta fase no encarga una pantalla móvil nueva.

### Hallazgos confirmados en la exploración

- DoctorChart ya agenda un recordatorio por correo para turnos confirmados a 24 horas. La cola actual usa identificador y versión del turno, vencimiento y deduplicación. El trabajador tiene reglas de compatibilidad heredadas que dependen del prefijo de correo en la clave. Revisar sus consultas y restricciones antes de agregar otro canal. Una fila WhatsApp debe conservar su propio vencimiento y estado.
- Pointly tiene una sección **Clientes inactivos** y un modal de WhatsApp que calcula días desde la última actividad, arma un texto y abre `wa.me`. Actualmente el operador envía el mensaje desde WhatsApp. El enlace manual y una entrega confirmada por API son eventos distintos.
- Pointly tiene correos automáticos de vencimiento de puntos con ventanas de 30 y 10 días. El código de correo no tiene una campaña de reactivación por inactividad. El alcance nuevo de Pointly se integra en **Clientes inactivos**.
- DoctorChart ya consume derechos comerciales de Bycode mediante contratos versionados y respuestas firmadas. Hay lectores con decodificación JSON estricta. Si hace falta exponer capacidad de WhatsApp, usar un contrato separado o una evolución compatible. El estado de vinculación y pago de Meta pertenece al servicio WhatsApp de Bycode.

## 3. Experiencia de administración y alta de Meta

1. El titular abre **Planes → WhatsApp** en Bycode o entra a la misma gestión desde DoctorChart o Pointly. Resolver la cuenta comercial seleccionada mediante la sesión y los permisos actuales. Si opera más de un negocio, identificar claramente cuál administra.
2. **Vincular número** abre el alta integrada de Meta (*Embedded Signup*) con la app de Bycode. El comercio elige su cuenta y número de WhatsApp Business, o configura un número dedicado. Usar el flujo oficial de coexistencia si corresponde al número y a la configuración habilitada por Meta.
3. El backend de Bycode correlaciona el resultado del alta con la sesión autenticada, el comercio y el origen autorizado, intercambia el código cuando corresponda y verifica en Meta qué cuenta de WhatsApp y qué número se vincularon. La pantalla muestra el número confirmado por el backend.
4. Si falta pago, mostrar **Configurar pago en Meta**. La carga y el manejo de tarjetas ocurren en Meta. Bycode muestra el estado verificable del canal. Mostrar que está listo solo si la evidencia disponible confirma los requisitos para enviar por esa cuenta y plantilla. Si Meta no expone una señal suficiente para un estado más específico, mostrar una explicación fiel y permitir volver a verificar.
5. Permitir reconectar o desvincular a quienes administran la cuenta. Al desvincular, revocar el acceso de Bycode según el flujo del proveedor y bloquear nuevos envíos hasta reconectar. Tratar los trabajos pendientes de forma que un cambio de número no los reenvíe automáticamente desde un remitente distinto.
6. Al terminar o cerrar el flujo, permitir volver al punto de partida en la app de origen. Usar destinos conocidos y el modelo de sesión existente. La apertura desde otro producto no crea una cuenta nueva, otro token de Meta para esa app ni otro número por aplicación.

**Estados que la pantalla debe distinguir cuando sean verificables:** sin vincular, vinculación incompleta, pago pendiente, listo, y acción requerida por desconexión o error. Dar instrucciones breves para el estado concreto. Usar controles accesibles con teclado, foco visible, mensajes legibles y diseño usable en móvil. Si se reutiliza una pantalla de gestión, probar entrada y regreso desde ambas apps.

## 4. Casos de uso incluidos

### DoctorChart — recordatorio de turno

- Mantener el evento y el horario ya usados por el recordatorio, con un WhatsApp programado 24 horas antes para el turno confirmado y el canal habilitado. Seguir la política existente para reservas hechas con menos de 24 horas. Cualquier horario nuevo requiere una decisión de producto.
- Registrar la preferencia para WhatsApp del destinatario del recordatorio. En turnos tomados por secretaría, seguir usando el contacto correcto de la reserva y distinguirlo del paciente cuando son personas distintas. Verificar la disponibilidad de esta preferencia en las entradas de reserva incluidas y documentar cualquier variante que deba habilitarse aparte.
- Al despachar, comprobar turno confirmado, versión vigente, fecha futura, teléfono válido y preferencia actual. Si hubo reprogramación, solo puede llegar el recordatorio de la versión vigente. Si se canceló antes de enviar, descartar el trabajo obsoleto. Usar una clave estable por turno, versión y tipo de aviso.
- Usar una plantilla de utilidad para el turno y remitir al portal de DoctorChart con el mínimo de datos. Evitar diagnóstico, motivo clínico, especialidad sensible, datos de la historia y enlaces que concedan acceso a una sesión. Conservar los correos y el acceso al portal existentes como flujos independientes.
- Usar los mismos criterios para un turno presencial y una teleconsulta cuando ambos entren al flujo habitual. La verificación real de la videollamada con Google Meet pertenece a otra fase.

### Pointly — reactivación de un cliente inactivo

- Aprovechar **Clientes inactivos** y el punto de entrada de WhatsApp existente. Mostrar el destinatario, el remitente que se usará y una vista previa del texto aprobado. Pedir confirmación para cada envío por la API en esta primera versión.
- El backend comprueba acceso del operador al comercio, pertenencia del cliente a ese comercio, condición de inactividad según las reglas vigentes, teléfono válido y autorización para recibir mensajes de reactivación. Obtener los días de la última actividad con datos autoritativos. Contemplar datos faltantes y un cliente que volvió antes de que se despache el aviso.
- El texto de invitación a volver se presenta como **marketing**. Usar las variables que acepte la plantilla aprobada. El texto libre o editable del enlace manual actual no es el contenido que se despacha por Cloud API. Tratar la acción `wa.me` como una ruta manual separada si se conserva en pantalla, sin registrar entrega automática ni usarla como salida automática ante un fallo.
- Distinguir solicitud aceptada, entrega confirmada y fallo. Reintentar la misma acción por corte de red o doble clic conserva la identidad del envío. Esta fase no incluye campañas masivas ni un proceso nuevo que contacte automáticamente a todos los clientes al cumplir cierta cantidad de días.
- Mantener independientes el correo de vencimiento de puntos y las demás comunicaciones existentes de Pointly.

## 5. Contrato compartido y comportamiento ante fallos

Reutilizar los patrones de autenticación y contratos internos de los repositorios. Los nombres concretos de campos y rutas se definen después de contrastar las convenciones existentes. El contrato debe cubrir:

- **Gestión humana autenticada** para consultar el estado, iniciar el alta, completar el retorno, reconectar y desvincular.
- **Solicitud interna de envío** autenticada por servicio, con cuenta comercial autorizada, app de origen autenticada, tipo de aviso, clave de idempotencia, destinatario, variables permitidas y vencimiento si corresponde. Bycode resuelve el remitente, la configuración y la plantilla desde la vinculación.
- **Estado del envío** accesible al consumidor autorizado, con identificador interno y estado apto para mostrar. Guardar la correlación con el identificador externo que devuelve Meta. Una aceptación de la API permite mostrar que está en proceso. La entrega se confirma por el evento pertinente.
- **Webhook de Meta** con verificación de alta y firma sobre el cuerpo original antes de procesar, límites de tamaño, deduplicación y control de pertenencia de cuenta y número. Repeticiones y eventos fuera de orden no deben duplicar envíos ni degradar un estado terminal por un aviso viejo.

Verificar autorización en Bycode incluso si la entrada pasó por el gateway. Un operador de otro comercio, una app sin permiso, un número que no pertenezca a la conexión o una clave reutilizada con parámetros distintos se rechazan. Las apps no reciben tokens de Meta ni pueden pedir que el servicio actúe como un remitente arbitrario. Usar secretos protegidos, conexiones con verificación TLS, registros sin tokens, teléfonos completos, cuerpos ni datos de pacientes, y acceso acotado al historial.

Guardar la solicitud de envío de forma durable. Un trabajador reclama trabajos con exclusión entre instancias y respeta las fechas útiles. Si hay un rechazo confirmado, aplicar los reintentos acotados que correspondan al tipo de error. Si Meta pudo haber aceptado el mensaje y se perdió la respuesta, dejarlo como **entrega sin confirmar** y reconciliar con la evidencia disponible antes de considerar un reenvío. No asumir que el proveedor ofrece idempotencia de extremo a extremo. La indisponibilidad de Meta, el pago pendiente, una plantilla inhabilitada o un canal apagado deben dejar un estado explicable. El negocio y el correo continúan.

Agregar un control para deshabilitar WhatsApp con un alcance adecuado a la activación gradual. Registrar métricas y razones operativas como solicitudes, entregas, rechazos, pendientes, conexión/pago y plantilla, evitando datos personales en la telemetría. Usar retención de datos según las políticas de cada repositorio. La administración de tarjetas, una bandeja de chat entrante y la reventa de mensajes están fuera de esta entrega.

## 6. Implementación por fases

1. **Orientación.** Leer `AGENTS.md` y las skills aplicables de los repositorios que se tocarán. Confirmar la correspondencia entre cuenta comercial de Bycode, titular de DoctorChart y negocio de Pointly con los flujos vigentes. Revisar estado de Git y conservar cambios existentes. Esta correspondencia pertenece a la implementación, no se debe adivinar a partir de un identificador del navegador.
2. **Servicio central y entorno de pruebas.** Implementar vinculación, credenciales, plantillas y cola de envíos en Bycode. Exponer los contratos vía gateway, con un proveedor simulado intercambiable por Meta Cloud API. Reutilizar configuraciones, arranque, API y telemetría existentes.
3. **Gestión y primera conexión.** Crear la pantalla de Bycode y probar entrada/retorno desde las dos apps. Verificar titularidad, estados, reconexión y enlaces de pago. Los casos locales usan cuentas y teléfonos ficticios.
4. **Integración de ambos productos.** Terminar el recorrido del recordatorio en DoctorChart y del envío confirmado desde **Clientes inactivos** en Pointly. Añadir regresiones dirigidas al código nuevo y a la continuidad del correo.
5. **Prueba real de Meta y preparación del piloto.** Usar el número de prueba para comprobar un envío real a un destinatario autorizado cuando se disponga de acceso. El número de prueba no sustituye la validación del alta de un comercio externo, su método de pago, su plantilla y el cargo en una cuenta real. Preparar los pasos y el estado de cada requisito para el propietario.

Los requisitos de App Review, la configuración OAuth, el webhook público HTTPS, las plantillas aprobadas y las opciones de pago de la cuenta piloto se verifican antes de habilitar clientes reales. No solicitar al propietario secretos que todavía no hacen falta para el trabajo local. Cuando sean necesarios, acordar una entrega por vía segura. No compartir tarjetas, tokens ni contraseñas en el chat o en Git.

## 7. Pruebas de aceptación

| Escenario | Resultado esperado |
| --- | --- |
| Titular entra desde Bycode, DoctorChart o Pointly | Llega a la misma administración del comercio y puede regresar a su origen. |
| Comerciante alterna entre dos cuentas | Cada cuenta muestra su propio número, permisos y estado. |
| Un comercio usa DoctorChart y Pointly | Ambas apps autorizadas usan el mismo número vinculado y los envíos quedan identificados por app. |
| Falta pago, el número se desvincula o Meta falla | El envío se suspende o falla con un estado claro. Los flujos existentes de correo y del producto completan su operación. |
| Meta acepta un mensaje y después avisa de entrega | El sistema muestra primero el estado intermedio y confirma la entrega una sola vez. Eventos repetidos o fuera de orden se procesan de forma consistente. |
| Doble clic, dos instancias o repetición de la solicitud | Un mismo aviso no se envía dos veces. Una clave repetida con otro contenido se rechaza. |
| Se pierde la respuesta de Meta después de enviar | El estado queda pendiente de conciliación. Un reintento automático no genera un segundo WhatsApp. |
| Turno reservado a diez días | Con reloj de prueba, no sale antes del vencimiento. Al llegar al plazo se genera el aviso. |
| Turno movido, cancelado o contacto que revocó su preferencia | No sale el aviso obsoleto. La versión vigente aplica cuando corresponde. |
| Dos roles gestionan una misma reserva | El recordatorio se dirige al contacto autorizado de la reserva. Agregar cobertura para el caso en que paciente y contacto son personas distintas. |
| Pointly muestra un cliente inactivo | La vista previa pinta los datos válidos. La acción solo genera el envío cuando el operador confirma y el destinatario cumple las condiciones. |
| Cliente de Pointly volvió, pertenece a otro comercio o no acepta reactivación | No se despacha el aviso. El operador recibe el estado correspondiente. |
| Webhook inválido, app ajena o acceso de otro comercio | Se rechaza el intento y no cambia el estado de ningún envío. |
| Uso con teclado y móvil | Gestión central y confirmación en Pointly se pueden completar, con foco visible, mensajes claros y estados de carga sin doble envío. |

Verificar los dos recorridos desde navegador y con el backend real local conectado al simulador. Usar fixtures sintéticos, reloj controlado para tareas diferidas y un entorno descartable con identidad verificada. Ejecutar pruebas de integración Go y frontend con los comandos de cada repo. Informar por separado las pruebas contra el simulador, el envío real con el número de prueba y el piloto con una cuenta de producción. Un nivel de prueba no acredita los otros.

## 8. PostgreSQL, producción y entrega

- Trabajar en los repositorios principales y preservar cambios ajenos, incluidos los archivos no rastreados. Leer el `AGENTS.md` de cada repositorio afectado antes de cualquier tarea de base de datos. Las políticas específicas de cada repo determinan la forma exacta de proceder.
- Para repositorios con `production: true`, preservar el baseline publicado. Si hacen falta tablas, columnas o índices, preparar migraciones incrementales versionadas con validación de identidad, checksum, catálogo, concurrencia, rollback y conservación de datos. Reutilizar el mecanismo local. Verificar en bases descartables propias e inspeccionadas, con la versión de PostgreSQL que corresponda.
- Mantener la activación de WhatsApp separada del despliegue. Documentar configuración, compatibilidad entre versiones e instrucciones de recuperación. Leer `docs/vps-operations.md` antes de preparar operaciones de VPS. Migrar una base real, desplegar, publicar o cambiar recursos externos requiere la autorización aplicable. No hacer commits ni pushes sin autorización expresa.
- Al devolver el trabajo, listar repositorios y archivos tocados, migraciones, configuración de ejemplo sin secretos, pasos de alta, pruebas efectivamente ejecutadas, limitaciones de cualquier simulación y requisitos reales pendientes. Entregar instrucciones de piloto y explicar cómo comprobar el cambio de estado y el cargo directo en Meta. No declarar listo para comercios un flujo probado únicamente en Docker.

## 9. Referencias de Meta para confirmar al implementar

- [Inicio de Cloud API y primer envío](https://developers.facebook.com/documentation/business-messaging/whatsapp/get-started) · [Recursos y número de prueba](https://developers.facebook.com/documentation/business-messaging/whatsapp/about-the-platform#test-resources)
- [Embedded Signup](https://developers.facebook.com/documentation/business-messaging/whatsapp/embedded-signup/overview) · [Alta como Tech Provider y medio de pago del cliente](https://developers.facebook.com/documentation/business-messaging/whatsapp/embedded-signup/onboarding-customers-as-a-tech-provider/) · [Coexistencia con la aplicación WhatsApp Business](https://developers.facebook.com/documentation/business-messaging/whatsapp/embedded-signup/onboarding-business-app-users/)
- [Categorías de plantillas](https://developers.facebook.com/documentation/business-messaging/whatsapp/templates/template-categorization) · [Precios](https://developers.facebook.com/documentation/business-messaging/whatsapp/pricing/) · [Política de mensajería](https://whatsappbusiness.com/policy/)
- [Webhooks](https://developers.facebook.com/documentation/business-messaging/whatsapp/webhooks/overview) · [Estados de entrega](https://developers.facebook.com/documentation/business-messaging/whatsapp/webhooks/reference/messages/status) · [Términos de facturación](https://www.whatsapp.com/legal/meta-terms-whatsapp-business?lang=es)
