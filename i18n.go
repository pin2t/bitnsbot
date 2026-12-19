package main

import "fmt"
import "strings"
import "time"
import "bitnsbot/chats"

// trans holds one language's translations, keyed by the English source string.
// A missing key falls back to itself.
type trans map[string]string

// english holds only the context keys: keys that are not themselves the word
// to show, used where one English word needs several translations.
var english = trans{
	"average-tx": "average",
	// a month on its own, as against one following a day
	"jan-alone": "jan",
	"feb-alone": "feb",
	"mar-alone": "mar",
	"apr-alone": "apr",
	"may-alone": "may",
	"jun-alone": "jun",
	"jul-alone": "jul",
	"aug-alone": "aug",
	"sep-alone": "sep",
	"oct-alone": "oct",
	"nov-alone": "nov",
	"dec-alone": "dec",
}

// langTrans holds the translations per language. English is not among them.
var langTrans = map[string]trans{
	// i18n-vet:translation ru
	"ru": {
		"Couldn't find transaction %s":                                    "Транзакция %s не найдена",
		"Transaction <code>%s</code>\n\n<pre>%s</pre>":                    "Транзакция <code>%s</code>\n\n<pre>%s</pre>",
		"Couldn't find block %d":                                          "Блок %d не найден",
		"%s doesn't look like a valid Bitcoin address":                    "%s не похож на действительный Bitcoin-адрес",
		"Address %s\n\n<pre>%s</pre>":                                     "Адрес %s\n\n<pre>%s</pre>",
		"Watching %s (%s)":                                                "Отслеживаю %s (%s)",
		"Watching %s":                                                     "Отслеживаю %s",
		"You're not watching %s":                                          "Вы не отслеживаете %s",
		"Stopped watching %s":                                             "Прекращено отслеживание %s",
		"Network fees projected from %s mempool transactions":             "Оценка комиссий сети на основе %s ожидающих транзакций",
		"Mempool\n\n<pre>%s</pre>":                                        "Мемпул\n\n<pre>%s</pre>",
		"%d. %s. %s mined, reward %s BTC, fees %s BTC, consumption %s GW": "%d. %s. %s добыто, награда %s BTC, комиссии %s BTC, потребление %s ГВт",
		"Top miners by blocks mined:":                                     "Топ майнеров:",
		"Bitcoin market\n\n<pre>%s</pre>":                                 "Рынок Bitcoin\n\n<pre>%s</pre>",
		"%s is sending %s to\n":                                           "%s отправляет %s на\n",
		"🔔 %s receiving %s. Transaction <code>%s</code>\nETA %s":          "🔔 %s получает %s. Транзакция <code>%s</code>\nETA %s",
		"🔔 %s receiving %s. Transaction <code>%s</code>":                  "🔔 %s получает %s. Транзакция <code>%s</code>",
		"Transaction <code>%s</code>":                                     "Транзакция <code>%s</code>",
		"Confirmed in block %d after %s. Transaction <code>%s</code>":     "Подтверждено в блоке %d через %s. Транзакция <code>%s</code>",
		"🔔 Transaction %s was confirmed in block %d after %s":             "🔔 Транзакция %s подтверждена в блоке %d через %s",
		"%s sent %s to %s. %s":                                            "%s отправил %s на %s. %s",
		"%s received %s. %s":                                              "%s получил %s. %s",
		"just now":                                                        "только что",
		"<a href=\"https://bitnsbot.com\">Bitnsbot</a>. I keep an eye on the Bitcoin network for you.":                              "<a href=\"https://bitnsbot.com\">Bitnsbot</a>. Я слежу за сетью Bitcoin.",
		"• <b>/info</b> — look up a transaction, block, or address\n":                                                               "• <b>/info</b> — информация о транзакциях, блоках и адресах в сети\n",
		"• <b>/watch</b> — get notified when an address receives a payment, or when a transaction confirms\n":                       "• <b>/watch</b> — подписка на уведомения об операциях по адресу, или о подтверждении транзакции\n",
		"• <b>/unwatch</b> — stop watching an address or transaction\n":                                                             "• <b>/unwatch</b> — отписка от уведомлений\n",
		"• <b>/watches</b> — list what you're currently watching\n":                                                                 "• <b>/watches</b> — список ваших подписок\n",
		"• <b>/fees</b> — show current network fee estimates\n":                                                                     "• <b>/fees</b> — текущие комиссии в сети\n",
		"• <b>/mempool</b> — show current mempool size and totals\n":                                                                "• <b>/mempool</b> — статистика транзакций ожидающих подтверждения (мемпула)\n",
		"• <b>/miners</b> — top mining pools by blocks mined\n":                                                                     "• <b>/miners</b> — статистика майнеров\n",
		"• <b>/market</b> — price, market cap, volume and recent changes\n":                                                         "• <b>/market</b> — рыночная информация\n",
		"• <b>/start</b> — show this message\n":                                                                                     "• <b>/start</b> — это сообщение\n",
		"Version %s. Build %s. Source code <a href=\"https://github.com/pin2t/bitnsbot\">bitnsbot</a>. Don't forget to give me a ⭐": "Версия %s. Сборка %s. Исходный код <a href=\"https://github.com/pin2t/bitnsbot\">bitnsbot</a>. Поставьте мне звезду",
		"Send an address or transaction to watch, optionally followed by an alias — all in one message, e.g. bc1q… John":            "Отправьте адрес или хеш транзакции для отслеживания (с алиасом через пробел), например bc1q... Иван",
		"Sorry, something went wrong saving that watch":                                                                             "Ошибка при записи отслеживания",
		"Sorry, this chat has reached the limit of %d subscriptions. Unwatch something first to add a new one.":                     "Извините, в этом чате достигнут лимит в %d подписок. Сначала отмените отслеживание, чтобы добавить новую.",
		"Send the watch you'd like to stop in a separate message":                                                                   "Отправьте адрес или хеш транзакции для прекращения отслеживания",
		"Sorry, something went wrong removing that watch":                                                                           "Ошибка прекращения отслеживания",
		"Sorry, something went wrong listing your watches":                                                                          "Ошибка чтения списка отслеживаний",
		"You're not watching anything yet":                                                                                          "Вы ничего не отслеживаете",
		"Your watches:":                                                                                                             "Вы отслеживаете:",
		"Addresses:":                                                                                                                "Адреса:",
		"Transactions:":                                                                                                             "Транзакции:",
		"Bitcoin node connection is not configured":                                                                                 "Нет соединения с сетью Bitcoin",
		"Fee estimates aren't available right now — couldn't read the mempool":                                                      "Оценка комиссий недоступна, не могу прочитать мемпул",
		"Fastest (10-20 min):":                                                                                                      "Скорейшее (10-20 мин):",
		"Medium (~1 h):":                                                                                                            "Эконом (около часа):",
		"Minimum (2+ h):":                                                                                                           "Минимальная (несколько часов):",
		" sat/vB":                                                                                                                   " сат/вБ",
		"projected from %s mempool transactions":                                                                                    "оценка на основе %s транзакций ожидающих подтверждения",
		"USD for a typical %d vB transaction":                                                                                       "Сумма в USD для типичной транзакции размером %d вБ",
		"Sorry, something went wrong reading the mempool":                                                                           "Ошибка чтения мемпула",
		"Size":         "Размер",
		"Transactions": "Транзакций",
		"%.1f tx/sec":  "%.1f тр/сек",
		"Flow rate":    "Скорость поступления",
		"Total flow":   "Оборот",
		"Total fees":   "Комиссий всего",
		"No miner statistics yet — still collecting": "Статистика в процессе сборка, подождите",
		"No price data yet — still fetching":         "Рыночные данные пока недоступны, попробуйте позже",
		"Price":                                      "Цена",
		"Market cap":                                 "Капитализация",
		"unavailable":                                "недоступно",
		"Volume 24h":                                 "Объем торгов за 24 ч",
		"1 day":                                      "1 день",
		"1 week":                                     "1 неделя",
		"1 month":                                    "1 месяц",
		"3 months":                                   "3 месяца",
		"1 year":                                     "1 год",
		"5 years":                                    "5 лет",
		"Changes":                                    "Изменения",
		"Fee":                                        "Комиссия",
		"ETA":                                        "Подтвердится через",
		"~10-20 min":                                 "~10-20 мин",
		"~1 hour":                                    "~1 час",
		"2+ hours":                                   "больше 2-х часов",
		"none":                                       "никому",
		"Sending":                                    "Сумма",
		"Change back":                                "Сдача",
		"Net":                                        "Отправлено",
		"Please send Bitcoin address or transaction or block number or block hash": "Укажите адрес Bitcoin, номер блока или хеш код транзакции",
		"Status":                        "Состояние",
		"unconfirmed (in mempool)":      "не подтверждена",
		"Confirmed":                     "Подтверждена",
		"Block":                         "Блок",
		"Amount":                        "Сумма",
		"confirmed (%d confirmations)":  "%d подтверждений",
		"Confirmations":                 "Подтверждений",
		"none (confirms in ~10-20 min)": "нет (подтвердится через ~10-20 мин)",
		"%d (block #%d)":                "%d (блок %d)",
		"none (coinbase)":               "нет (награда)",
		"sats":                          "сат",
		"B":                             "Б",
		" KB":                           " кБ",
		" MB":                           " МБ",
		" GB":                           " ГБ",
		" TB":                           " ТБ",
		" PB":                           " ПБ",
		" EB":                           " ЕБ",
		"Inputs":                        "Входы",
		"coinbase (newly generated))":   "нет (вновь сгенерированные монеты)",
		"Outputs":                       "Выходы",
		"Sorry, something went wrong fetching that block":     "Ошибка чтения блока",
		"Sorry, something went wrong looking up that address": "Ошибка проверки адреса",
		"Type":     "Тип",
		"Activity": "Активность",
		"unavailable (address index is still building)": "Недоступно, информация собирается",
		"Balance":                    "Баланс",
		"Total received":             "Всего получено",
		"Total sent":                 "Всего отправлено",
		"First tx":                   "Первая операция",
		"Last tx":                    "Последняя операция",
		"Activity period":            "Период активности",
		"Hash":                       "Хеш",
		"Time":                       "Время",
		"Miner":                      "Майнер",
		"Difficulty":                 "Сложность",
		"Fees":                       "Комиссии",
		"none (coinbase only)":       "нет (присутствует только coinbase)",
		"lowest":                     "минимальная",
		"average":                    "средняя",
		"highest":                    "максимальная",
		"Tx sizes":                   "Размеры транзакций",
		"minimum":                    "минимальный",
		"average-tx":                 "средний",
		"maximum":                    "максимальный",
		"Reward":                     "Награда",
		"Reward + fees":              "Награда + комиссии",
		"Block #%d\n\n<pre>%s</pre>": "Блок %d\n\n<pre>%s</pre>",
		" T":                         " трлн",
		" B":                         " млрд",
		" M":                         " млн",
		"sat/vB":                     "сат/вБ",
		"January":                    "января",
		"February":                   "февраля",
		"March":                      "марта",
		"April":                      "апреля",
		"May":                        "мая",
		"June":                       "июня",
		"July":                       "июля",
		"August":                     "августа",
		"September":                  "сентября",
		"October":                    "октября",
		"November":                   "ноября",
		"December":                   "декабря",
		"none (confirms in":          "нет (подтвердится через",
		" (%s vB)":                   " (%s вБ)",
		// the Mini App's block, transaction, address, miner and market sections
		"Unknown":      "неизвестен",
		"%s txs":       "%s тр.",
		"Blocks mined": "Блоков добыто",
		"Consumption":  "Потребление",
		"this does not look like a Bitcoin address": "не Bitcoin-адрес",
		"1 d":  "1 д",
		"1 w":  "1 н",
		"1 mo": "1 мес",
		"3 mo": "3 мес",
		"1 y":  "1 г",
		"5 y":  "5 л",
		// the Mini App's miner chart
		"last 30 days":   "за 30 дней",
		"last 13 weeks":  "за 13 недель",
		"last 12 months": "за 12 месяцев",
		"jan":            "янв",
		"feb":            "фев",
		"mar":            "мар",
		"apr":            "апр",
		"may":            "мая",
		"jun":            "июн",
		"jul":            "июл",
		"aug":            "авг",
		"sep":            "сен",
		"oct":            "окт",
		"nov":            "ноя",
		"dec":            "дек",
		"jan-alone":      "янв",
		"feb-alone":      "фев",
		"mar-alone":      "мар",
		"apr-alone":      "апр",
		"may-alone":      "май",
		"jun-alone":      "июн",
		"jul-alone":      "июл",
		"aug-alone":      "авг",
		"sep-alone":      "сен",
		"oct-alone":      "окт",
		"nov-alone":      "ноя",
		"dec-alone":      "дек",
	},
	// i18n-vet:end translation

	// i18n-vet:translation es
	"es": {
		"Couldn't find transaction %s":                                    "No se encontró la transacción %s",
		"Transaction <code>%s</code>\n\n<pre>%s</pre>":                    "Transacción <code>%s</code>\n\n<pre>%s</pre>",
		"Couldn't find block %d":                                          "No se encontró el bloque %d",
		"%s doesn't look like a valid Bitcoin address":                    "%s no parece una dirección Bitcoin válida",
		"Address %s\n\n<pre>%s</pre>":                                     "Dirección %s\n\n<pre>%s</pre>",
		"Watching %s (%s)":                                                "Observando %s (%s)",
		"Watching %s":                                                     "Observando %s",
		"You're not watching %s":                                          "No estás observando %s",
		"Stopped watching %s":                                             "Se dejó de observar %s",
		"Network fees projected from %s mempool transactions":             "Comisiones de red proyectadas de %s transacciones del mempool",
		"Mempool\n\n<pre>%s</pre>":                                        "Mempool\n\n<pre>%s</pre>",
		"%d. %s. %s mined, reward %s BTC, fees %s BTC, consumption %s GW": "%d. %s. %s minado, recompensa %s BTC, comisiones %s BTC, consumo %s GW",
		"Top miners by blocks mined:":                                     "Principales mineros por bloques minados:",
		"Bitcoin market\n\n<pre>%s</pre>":                                 "Mercado Bitcoin\n\n<pre>%s</pre>",
		"%s is sending %s to\n":                                           "%s está enviando %s a\n",
		"🔔 %s receiving %s. Transaction <code>%s</code>\nETA %s":          "🔔 %s recibiendo %s. Transacción <code>%s</code>\nETA %s",
		"🔔 %s receiving %s. Transaction <code>%s</code>":                  "🔔 %s recibiendo %s. Transacción <code>%s</code>",
		"Transaction <code>%s</code>":                                     "Transacción <code>%s</code>",
		"Confirmed in block %d after %s. Transaction <code>%s</code>":     "Confirmado en bloque %d después de %s. Transacción <code>%s</code>",
		"🔔 Transaction %s was confirmed in block %d after %s":             "🔔 Transacción %s fue confirmada en bloque %d después de %s",
		"%s sent %s to %s. %s":                                            "%s envió %s a %s. %s",
		"%s received %s. %s":                                              "%s recibió %s. %s",
		"just now":                                                        "ahora mismo",
		"<a href=\"https://bitnsbot.com\">Bitnsbot</a>. I keep an eye on the Bitcoin network for you.":                              "<a href=\"https://bitnsbot.com\">Bitnsbot</a>. Vigilo la red Bitcoin por ti.",
		"• <b>/info</b> — look up a transaction, block, or address\n":                                                               "• <b>/info</b> — consultar una transacción, bloque o dirección\n",
		"• <b>/watch</b> — get notified when an address receives a payment, or when a transaction confirms\n":                       "• <b>/watch</b> — recibir notificaciones cuando una dirección recibe un pago o una transacción se confirma\n",
		"• <b>/unwatch</b> — stop watching an address or transaction\n":                                                             "• <b>/unwatch</b> — dejar de observar una dirección o transacción\n",
		"• <b>/watches</b> — list what you're currently watching\n":                                                                 "• <b>/watches</b> — lista de lo que estás observando\n",
		"• <b>/fees</b> — show current network fee estimates\n":                                                                     "• <b>/fees</b> — mostrar estimaciones de comisiones de red\n",
		"• <b>/mempool</b> — show current mempool size and totals\n":                                                                "• <b>/mempool</b> — mostrar tamaño y totales del mempool\n",
		"• <b>/miners</b> — top mining pools by blocks mined\n":                                                                     "• <b>/miners</b> — principales pools de minería por bloques minados\n",
		"• <b>/market</b> — price, market cap, volume and recent changes\n":                                                         "• <b>/market</b> — precio, capitalización, volumen y cambios recientes\n",
		"• <b>/start</b> — show this message\n":                                                                                     "• <b>/start</b> — mostrar este mensaje\n",
		"Version %s. Build %s. Source code <a href=\"https://github.com/pin2t/bitnsbot\">bitnsbot</a>. Don't forget to give me a ⭐": "Versión %s. Build %s. Código fuente <a href=\"https://github.com/pin2t/bitnsbot\">bitnsbot</a>. No olvides darme una ⭐",
		"Send an address or transaction to watch, optionally followed by an alias — all in one message, e.g. bc1q… John":            "Envía una dirección o transacción para observar, opcionalmente seguida de un alias — todo en un mensaje, ej. bc1q… John",
		"Sorry, something went wrong saving that watch":                                                                             "Error al guardar la observación",
		"Sorry, this chat has reached the limit of %d subscriptions. Unwatch something first to add a new one.":                     "Lo siento, este chat alcanzó el límite de %d suscripciones. Deja de observar algo primero para añadir una nueva.",
		"Send the watch you'd like to stop in a separate message":                                                                   "Envía la observación que quieres detener en un mensaje aparte",
		"Sorry, something went wrong removing that watch":                                                                           "Error al eliminar la observación",
		"Sorry, something went wrong listing your watches":                                                                          "Error al listar tus observaciones",
		"You're not watching anything yet":                                                                                          "No estás observando nada todavía",
		"Your watches:":                                                                                                             "Tus observaciones:",
		"Addresses:":                                                                                                                "Direcciones:",
		"Transactions:":                                                                                                             "Transacciones:",
		"Bitcoin node connection is not configured":                                                                                 "Conexión al nodo Bitcoin no configurada",
		"Fee estimates aren't available right now — couldn't read the mempool":                                                      "Estimaciones de comisiones no disponibles — no se pudo leer el mempool",
		"Fastest (10-20 min):":                                                                                                      "Más rápida (10-20 min):",
		"Medium (~1 h):":                                                                                                            "Media (~1 h):",
		"Minimum (2+ h):":                                                                                                           "Mínima (2+ h):",
		" sat/vB":                                                                                                                   " sat/vB",
		"projected from %s mempool transactions":                                                                                    "proyectado de %s transacciones del mempool",
		"USD for a typical %d vB transaction":                                                                                       "USD para una transacción típica de %d vB",
		"Sorry, something went wrong reading the mempool":                                                                           "Error al leer el mempool",
		"Size":         "Tamaño",
		"Transactions": "Transacciones",
		"%.1f tx/sec":  "%.1f tx/s",
		"Flow rate":    "Flujo",
		"Total flow":   "Flujo total",
		"Total fees":   "Comisiones totales",
		"No miner statistics yet — still collecting": "Sin estadísticas de mineros todavía — recopilando",
		"No price data yet — still fetching":         "Sin datos de precio todavía — obteniendo",
		"Price":                                      "Precio",
		"Market cap":                                 "Cap. de mercado",
		"unavailable":                                "no disponible",
		"Volume 24h":                                 "Volumen 24h",
		"1 day":                                      "24 h",
		"1 week":                                     "1 sem",
		"1 month":                                    "1 mes",
		"3 months":                                   "3 meses",
		"1 year":                                     "1 año",
		"5 years":                                    "5 años",
		"Changes":                                    "Cambios",
		"Fee":                                        "Comisión",
		"ETA":                                        "Confirmación",
		"~10-20 min":                                 "~10-20 min",
		"~1 hour":                                    "~1 hora",
		"2+ hours":                                   "2+ horas",
		"none":                                       "ninguno",
		"Sending":                                    "Enviando",
		"Change back":                                "Cambio",
		"Net":                                        "Neto",
		"Please send Bitcoin address or transaction or block number or block hash": "Envía una dirección Bitcoin, transacción, número de bloque o hash de bloque",
		"Status":                        "Estado",
		"unconfirmed (in mempool)":      "no confirmada (en mempool)",
		"Confirmed":                     "Confirmada",
		"Block":                         "Bloque",
		"Amount":                        "Monto",
		"confirmed (%d confirmations)":  "confirmada (%d confirmaciones)",
		"Confirmations":                 "Confirmaciones",
		"none (confirms in ~10-20 min)": "ninguna (~10-20 min)",
		"%d (block #%d)":                "%d (bloque %d)",
		"none (coinbase)":               "ninguna (coinbase)",
		"sats":                          "sats",
		" bytes":                        " bytes",
		"Inputs":                        "Entradas",
		"coinbase (newly generated))":   "coinbase (recién generado)",
		"Outputs":                       "Salidas",
		"Sorry, something went wrong fetching that block":     "Error al obtener ese bloque",
		"Sorry, something went wrong looking up that address": "Error al buscar esa dirección",
		"Type":     "Tipo",
		"Activity": "Actividad",
		"unavailable (address index is still building)": "no disponible (el índice de direcciones se está construyendo)",
		"Balance":                    "Balance",
		"Total received":             "Total recibido",
		"Total sent":                 "Total enviado",
		"First tx":                   "Primera tx",
		"Last tx":                    "Última tx",
		"Activity period":            "Período de actividad",
		"Hash":                       "Hash",
		"Time":                       "Tiempo",
		"Miner":                      "Minero",
		"Difficulty":                 "Dificultad",
		"Fees":                       "Comisiones",
		"none (coinbase only)":       "ninguna (solo coinbase)",
		"lowest":                     "más baja",
		"average":                    "promedio",
		"highest":                    "más alta",
		"Tx sizes":                   "Tamaños tx",
		"minimum":                    "mínimo",
		"average-tx":                 "promedio",
		"maximum":                    "máximo",
		"Reward":                     "Recompensa",
		"Reward + fees":              "Recompensa + comisiones",
		"Block #%d\n\n<pre>%s</pre>": "Bloque #%d\n\n<pre>%s</pre>",
		"B":                          "B",
		" T":                         " k",
		" M":                         " M",
		" B":                         " G",
		"sat/vB":                     "sat/vB",
		" KB":                        " KB",
		" MB":                        " MB",
		" GB":                        " GB",
		" TB":                        " TB",
		" PB":                        " PB",
		" EB":                        " EB",
		"January":                    "enero",
		"February":                   "febrero",
		"March":                      "marzo",
		"April":                      "abril",
		"May":                        "mayo",
		"June":                       "junio",
		"July":                       "julio",
		"August":                     "agosto",
		"September":                  "septiembre",
		"October":                    "octubre",
		"November":                   "noviembre",
		"December":                   "diciembre",
		"none (confirms in":          "ninguna (se confirma en",
		" (%s vB)":                   " (%s vB)",
		// the Mini App's block, transaction, address, miner and market sections
		"Unknown":      "desconocido",
		"%s txs":       "%s tx",
		"Blocks mined": "Bloques minados",
		"Consumption":  "Consumo",
		"this does not look like a Bitcoin address": "esto no parece una dirección Bitcoin",
		"1 d":  "1 d",
		"1 w":  "1 sem",
		"1 mo": "1 mes",
		"3 mo": "3 mes",
		"1 y":  "1 a",
		"5 y":  "5 a",
		// the Mini App's miner chart
		"last 30 days":   "últimos 30 días",
		"last 13 weeks":  "últimas 13 semanas",
		"last 12 months": "últimos 12 meses",
		"jan":            "ene",
		"feb":            "feb",
		"mar":            "mar",
		"apr":            "abr",
		"may":            "may",
		"jun":            "jun",
		"jul":            "jul",
		"aug":            "ago",
		"sep":            "sep",
		"oct":            "oct",
		"nov":            "nov",
		"dec":            "dic",
		"jan-alone":      "ene",
		"feb-alone":      "feb",
		"mar-alone":      "mar",
		"apr-alone":      "abr",
		"may-alone":      "may",
		"jun-alone":      "jun",
		"jul-alone":      "jul",
		"aug-alone":      "ago",
		"sep-alone":      "sep",
		"oct-alone":      "oct",
		"nov-alone":      "nov",
		"dec-alone":      "dic",
	},
	// i18n-vet:end translation
}

// chatLang is the language a chat's client last reported, "" when it never
// has.
func chatLang(platform string, chat int64) string { return chats.Language(platform, chat) }

// i18n returns the translations for a chat's language.
func i18n(platform string, chat int64) trans { return i18nl(chatLang(platform, chat)) }

// i18nl returns the translations for a language code, english when there are
// none.
func i18nl(lang string) trans {
	if t, ok := langTrans[lang]; ok { return t }
	return english
}

// Sprintf is fmt.Sprintf with the format string translated.
func (t trans) Sprintf(format string, a ...any) string {
	if t != nil {
		if translated, ok := t[format]; ok {
			return fmt.Sprintf(translated, a...)
		}
	}
	return fmt.Sprintf(format, a...)
}

// String returns the translation of s, or s itself when there is none.
func (t trans) String(s string) string {
	if t != nil {
		if translated, ok := t[s]; ok {
			return translated
		}
	}
	return s
}

// pluralTr holds one language's plural forms: a key names the unit and its
// forms each hold one %d. The number of forms decides the rule Plural applies.
type pluralTr map[string][]string

// plurals holds the plural forms per language, English included. The "-ago"
// keys are whole phrases and the "-after" ones follow "after". i18n-vet checks
// the keys between the markers.
var plurals = map[string]pluralTr{
	// i18n-vet:plurals en
	"en": {
		"minute-ago":   {"%d minute ago", "%d minutes ago"},
		"hour-ago":     {"%d hour ago", "%d hours ago"},
		"day-ago":      {"%d day ago", "%d days ago"},
		"month-ago":    {"%d month ago", "%d months ago"},
		"year":         {"%d year", "%d years"},
		"month":        {"%d month", "%d months"},
		"day":          {"%d day", "%d days"},
		"hour":         {"%d hour", "%d hours"},
		"minute":       {"%d minute", "%d minutes"},
		"minute-after": {"%d minute", "%d minutes"},
		"second-after": {"%d second", "%d seconds"},
		"block":        {"%d block", "%d blocks"},
	},
	// i18n-vet:end plurals
	// i18n-vet:plurals ru
	"ru": {
		"minute-ago":   {"%d минуту назад", "%d минуты назад", "%d минут назад"},
		"hour-ago":     {"%d час назад", "%d часа назад", "%d часов назад"},
		"day-ago":      {"%d день назад", "%d дня назад", "%d дней назад"},
		"month-ago":    {"%d месяц назад", "%d месяца назад", "%d месяцев назад"},
		"year":         {"%d год", "%d года", "%d лет"},
		"month":        {"%d месяц", "%d месяца", "%d месяцев"},
		"day":          {"%d день", "%d дня", "%d дней"},
		"hour":         {"%d час", "%d часа", "%d часов"},
		"minute":       {"%d минута", "%d минуты", "%d минут"},
		"minute-after": {"%d минуту", "%d минуты", "%d минут"},
		"second-after": {"%d секунду", "%d секунды", "%d секунд"},
		"block":        {"%d блок", "%d блока", "%d блоков"},
	},
	// i18n-vet:end plurals
	// i18n-vet:plurals es
	"es": {
		"minute-ago":   {"hace %d minuto", "hace %d minutos"},
		"hour-ago":     {"hace %d hora", "hace %d horas"},
		"day-ago":      {"hace %d día", "hace %d días"},
		"month-ago":    {"hace %d mes", "hace %d meses"},
		"year":         {"%d año", "%d años"},
		"month":        {"%d mes", "%d meses"},
		"day":          {"%d día", "%d días"},
		"hour":         {"%d hora", "%d horas"},
		"minute":       {"%d minuto", "%d minutos"},
		"minute-after": {"%d minuto", "%d minutos"},
		"second-after": {"%d segundo", "%d segundos"},
		"block":        {"%d bloque", "%d bloques"},
	},
	// i18n-vet:end plurals
}

// i18np returns the plural forms for a language, English when there are none.
func i18np(lang string) pluralTr {
	if p, ok := plurals[lang]; ok { return p }
	return plurals["en"]
}

// Plural renders n in the form its count needs: two forms are one and other,
// three follow the Russian rule. A missing key falls back to English.
func (p pluralTr) Plural(n int64, key string) string {
	var forms, ok = p[key]
	if !ok { forms, ok = plurals["en"][key] }
	if !ok { return fmt.Sprintf("%d %s", n, key) }
	var nn = n
	if n < 0 { nn = -n }
	var i = 0
	switch {
	case len(forms) == 2 && nn != 1: i = 1
	case len(forms) == 3 && (nn%10 == 0 || nn%10 >= 5 || nn%100 >= 11 && nn%100 <= 14): i = 2
	case len(forms) == 3 && nn%10 != 1: i = 1
	}
	return fmt.Sprintf(forms[i], n)
}

// DateTime formats tm as "2 January 2006 15:04" with the month translated.
func (t trans) DateTime(tm time.Time) string { return t.date(tm, "2 January 2006 15:04") }

// Date is DateTime without the clock time.
func (t trans) Date(tm time.Time) string { return t.date(tm, "2 January 2006") }

func (t trans) date(tm time.Time, layout string) string {
	var formatted = tm.Format(layout)
	if t == nil { return formatted }
	var month = tm.Month().String()
	if translated, ok := t[month]; ok {
		formatted = strings.Replace(formatted, month, translated, 1)
	}
	return formatted
}
