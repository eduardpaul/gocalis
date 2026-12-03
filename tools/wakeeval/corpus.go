package main

// The corpus is synthesized Spanish: every phrase in every voice of the TTS
// model. It is a stand-in for recordings of the household, which is what the
// thresholds should finally be checked against (gocalis's diagnostics can
// keep them), but it exercises every stage the same way.

// wakeAlone is the wake word said and then a pause for the reply: each is
// spoken as <wake word><ending>.
var wakeAlone = []string{
	".",
	"!",
}

// commands follow the wake word: in one breath ("Hey Alfred, enciende la luz")
// or after the reply.
var commands = []string{
	"enciende la luz del salón",
	"apaga la televisión",
	"qué hora es",
	"sube la persiana del dormitorio",
	"pon música relajante",
	"abre la puerta del garaje",
	"baja la temperatura a veinte grados",
	"qué tiempo hará mañana",
	"cierra las persianas",
	"apaga todas las luces",
	"enciende el ventilador",
	"pon una alarma a las siete",
	"quién está en la puerta",
	"llama a María",
	"para la música",
}

// nearMisses sound like the wake word, or start like it. The spotter may
// fire on them; nobody said the wake word.
var nearMisses = []string{
	"Hey, Alberto, ven un momento.",
	"Oye, Alfonso, ¿dónde estás?",
	"Ey, al frente hay un coche.",
	"Hey, ¿alguien ha visto mi móvil?",
	"Hay alfombras nuevas en la tienda.",
	"Pon la alfombra en el pasillo.",
	"Mira al frente, por favor.",
	"El fresco de la tarde es agradable.",
	"Alberto viene mañana a cenar.",
	"Al fondo a la derecha está el baño.",
	"Alfonso llega tarde otra vez.",
	"Necesito un alfiler para la tela.",
	"La alfalfa ya está verde.",
	"Algo raro pasa con la nevera.",
	"Ahora freímos las patatas.",
	"Le dije que no al fregadero nuevo.",
	"El alférez llegó al cuartel.",
	"Habla francés con su abuela.",
	"Al freír el huevo se rompió.",
	"Alfa, beta y gamma.",
	"Sal fría en la mesa.",
	"El alfabeto tiene veintisiete letras.",
	"Elfo y hada en el cuento.",
	"Al final fuimos al cine.",
	"Fred es mi vecino.",
}

// speech is ordinary talk in the room: the television, a conversation.
var speech = []string{
	"Hoy hace un día estupendo para pasear por el parque.",
	"¿Has visto dónde dejé las llaves del coche?",
	"Las noticias dicen que mañana lloverá en el norte.",
	"Voy a preparar la cena, ¿te apetece pasta?",
	"El partido empieza a las nueve de la noche.",
	"Mi hermana llega en el tren de las cinco.",
	"No olvides comprar leche y pan cuando salgas.",
	"La reunión se ha aplazado hasta el jueves.",
	"Ese libro me lo regaló mi abuelo hace años.",
	"Tenemos que llamar al fontanero esta semana.",
	"En verano solemos ir a la playa con los niños.",
	"La película de anoche fue bastante aburrida.",
	"El médico me ha dicho que descanse un poco.",
	"Ya he regado las plantas del balcón.",
	"Ponte la chaqueta que hace frío fuera.",
	"El precio de la fruta ha subido mucho.",
	"Esta tarde vienen los primos a merendar.",
	"Recuerda que el perro necesita salir antes de dormir.",
	"Los vecinos de arriba han hecho obra otra vez.",
	"Mañana tengo que madrugar para ir al trabajo.",
}
