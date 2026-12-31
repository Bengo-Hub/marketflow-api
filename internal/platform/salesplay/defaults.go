package salesplay

import "strings"

// Default is the shipped play of a business type; an unknown type gets the general one. A type
// without delivery words says nothing about delivery until the business writes its own or has
// delivery areas in logistics-api: nothing is assumed for it.
func Default(businessType string) Play {
	switch strings.ToLower(strings.TrimSpace(businessType)) {
	case "flp":
		return forever()
	case "restaurant", "cafe":
		return Play{Steps: []Step{
			{Key: "table_or_order", ToDo: "Confirm the table or the order, with the total", Topics: []string{TopicBuy, TopicAdvice}, Goal: "a table held for them, or their order ready when they arrive",
				Title: "Let me set this up for you", Benefit: "Tell me the day, the time and how many you are, and I'll confirm your table or your order with the total before you come.",
				Button: "Confirm it for me", Done: "Thank you! I'll confirm it with you on {phone}.",
				Ask: Field{Name: "wants", Label: "Day, time and number of guests, or what you'd like to order", Placeholder: "e.g. Friday 7pm, 4 people"}},
			story("Come and talk to us"),
		}}
	case "retail", "ecommerce":
		return Play{Steps: []Step{
			{Key: "price_and_delivery", ToDo: "Send the total with delivery and how to pay", Topics: []string{TopicBuy}, Goal: "their order, with the full amount known before they pay",
				Title: "Get the full price to your door", Benefit: "Tell me the item and your town, and I'll send you the total with delivery and how to pay, so there are no surprises.",
				Button: "Send me the total", Done: "Thank you! The total with delivery comes to you on {phone}.",
				Ask: Field{Name: "wants", Label: "Which item, and your town", Placeholder: "e.g. school shoes size 5, Kisumu"}},
			match("Tell me what you need it for and your budget, and I'll pick the two best options for you."),
			story("Talk to us"),
		}}
	case "salon":
		return Play{Steps: []Step{
			{Key: "appointment", ToDo: "Confirm the time and the price", Topics: []string{TopicBuy, TopicAdvice}, Goal: "their appointment, at a time that suits them",
				Title: "Reserve your time", Benefit: "Tell me the service and the time you'd like, and I'll confirm both the slot and the price before you come.",
				Button: "Reserve my time", Done: "Thank you! I'll confirm your time on {phone}.",
				Ask: Field{Name: "wants", Label: "Service, day and time", Placeholder: "e.g. braids, Saturday 10am"}},
			story("Talk to us"),
		}}
	case "pharmacy":
		// The form never asks what the medicine is for.
		return Play{Steps: []Step{
			{Key: "stock_check", ToDo: "Confirm stock and price", Topics: []string{TopicBuy}, Goal: "the item's stock and price confirmed for them",
				Title: "Let me check it for you", Benefit: "Tell me the item and I'll confirm the stock and the price before you make the trip.",
				Button: "Check it for me", Done: "Thank you! I'll confirm it on {phone}.",
				Ask: Field{Name: "wants", Label: "Which item", Placeholder: "Name on the packet"}},
			{Key: "pharmacist", ToDo: "Call back in private", Topics: []string{TopicHealth, TopicAdvice}, Goal: "a private word with the pharmacist",
				Title: "Speak to the pharmacist", Benefit: "The pharmacist calls you back in private and answers your question. You don't need to write it here.",
				Button: "Call me back", Done: "Thank you! The pharmacist calls you on {phone}.",
				Ask: Field{Name: "time", Label: "Best time to call", Placeholder: "e.g. today after 4pm"}},
			story("Talk to us"),
		}}
	case "hospitality":
		return Play{Steps: []Step{
			{Key: "dates", ToDo: "Send the free rooms and the total", Topics: []string{TopicBuy, TopicAdvice}, Goal: "their stay, with the room and total confirmed",
				Title: "Check your dates", Benefit: "Give me your dates and the number of guests, and I'll come back with the free rooms, the total and what is included.",
				Button: "Check my dates", Done: "Thank you! Your rooms and the total come to you on {phone}.",
				Ask: Field{Name: "wants", Label: "Dates and number of guests", Placeholder: "e.g. 12 to 14 March, 2 adults"}},
			story("Talk to us"),
		}}
	case "services":
		return Play{Steps: []Step{
			{Key: "quote", ToDo: "Send the quote", Topics: []string{TopicBuy, TopicAdvice}, Goal: "a clear quote for their job",
				Title: "Get your quote", Benefit: "Describe the job in a line or two and I'll prepare a clear quote: what is included, how long it takes and what it costs.",
				Button: "Prepare my quote", Done: "Thank you! Your quote comes to you on {phone}.",
				Ask: Field{Name: "wants", Label: "What do you need done?", Placeholder: "e.g. repaint a 3 bedroom house in Nakuru"}},
			story("Book a consultation"),
		}}
	case "saas", "codevertex":
		return Play{Steps: []Step{
			{Key: "demo", ToDo: "Agree a time for the demo", Topics: []string{TopicBuy, TopicAdvice}, Goal: "a demo on their own kind of business",
				Title: "See it with your own business", Benefit: "Tell me what you run and I'll show you the system set up for that kind of business, with the exact price for your size.",
				Button: "Set up my demo", Done: "Thank you! We'll agree the time with you on {phone}.",
				Ask: Field{Name: "wants", Label: "What do you run, and how many branches or users?", Placeholder: "e.g. 2 pharmacies, 6 users"}},
			story("Book a demo"),
		}}
	}
	return Play{Steps: []Step{
		{Key: "answer", ToDo: "Send the right option with the full cost", Topics: []string{TopicBuy, TopicAdvice}, Goal: "the right offer, with the full cost known before they decide",
			Title: "Let me prepare this for you", Benefit: "Tell me what you need, and I'll send you the right option with the full cost, so you can decide in one go.",
			Button: "Prepare it for me", Done: "Thank you! It comes to you on {phone}.",
			Ask: Field{Name: "wants", Label: "What do you need?", Placeholder: "A line is enough"}},
		story("Talk to us"),
	}}
}

// story is the step for "how does it work": a call with the people behind the business.
func story(title string) Step {
	return Step{Key: "call", Topics: []string{TopicBusiness}, Goal: "a short one-to-one call", Title: title}
}

func match(benefit string) Step {
	return Step{Key: "match", ToDo: "Send two picks with prices", Topics: []string{TopicAdvice}, Goal: "the option that really fits them",
		Title: "Let me pick the right one for you", Benefit: benefit, Button: "Pick for me", Done: "Thank you! My picks come to you on {phone}.",
		Ask: Field{Name: "wants", Label: "What is it for, and your budget?", Placeholder: "A line is enough"}}
}

// Towns around Nairobi a rider or a parcel shop reaches.
var nairobiArea = []string{"Nairobi", "Westlands", "Kilimani", "Karen", "Langata", "Embakasi", "Kasarani", "Umoja", "Donholm", "South B", "South C",
	"Ngong", "Rongai", "Kiserian", "Kitengela", "Athi River", "Syokimau", "Mlolongo", "Kikuyu", "Ruaka", "Kiambu", "Ruiru", "Juja", "Thika", "Limuru"}

// forever is the play of every Forever distributor in Kenya.
//
// Courier charges: the owner's usual ones (2026-12-31). Easy Coach's own parcel page lists KES 350
// for a parcel up to 7 kg and 300 for a small envelope, G4S tables put Kisumu near KES 504 and
// Mombasa near KES 660, so the words say "about". Towns: the companies' published routes, read the
// same day.
func forever() Play {
	return Play{
		Delivery: "Yes, we deliver to every part of Kenya and across East Africa, Uganda and Tanzania included. Parcels travel by G4S, Fargo Courier (Wells Fargo), Easy Coach, Ena Coach, Guardian or the courier the customer prefers. In Nairobi and nearby towns a rider or a parcel shop brings it. The customer chooses, and the exact charge is confirmed before they pay.",
		Couriers: []Courier{
			{Name: "Rider or parcel shop", Price: "KES 200 to 500, depending on the area", Towns: nairobiArea},
			{Name: "Easy Coach", Price: "about KES 300", Towns: []string{"Nakuru", "Kericho", "Kisumu", "Kisii", "Eldoret", "Kitale", "Kakamega", "Mumias", "Bungoma", "Busia", "Malaba", "Siaya", "Bondo", "Mbale"},
				Note: "collected at its office in the town"},
			{Name: "Ena Coach", Price: "about KES 300", Towns: []string{"Naivasha", "Kisumu", "Kisii", "Homa Bay", "Migori", "Kakamega", "Busia", "Siaya", "Mombasa"},
				Note: "collected at its office in the town"},
			{Name: "Guardian", Price: "about KES 350", Towns: []string{"Narok", "Nakuru", "Kericho", "Kisumu", "Kisii", "Homa Bay", "Migori", "Kakamega", "Busia", "Siaya", "Bondo", "Mbale"},
				Note: "collected at its office in the town"},
			{Name: "G4S", Price: "about KES 490", Note: "a little more for the coast and far towns"},
			{Name: "Fargo Courier (Wells Fargo)", Note: "has branches in small towns too"},
			{Name: "Cross-border courier", Towns: []string{"Uganda", "Kampala", "Entebbe", "Jinja", "Mbale Uganda", "Tanzania", "Arusha", "Moshi", "Mwanza", "Dar es Salaam", "Dodoma"},
				Note: "the charge depends on the town and the weight"},
		},
		Proof: []Proof{
			// ThisDay interview with Forever's country manager in Nigeria, read 2026-12-31.
			{Text: "Forever rewards distributors who qualify with a paid trip for two. At the Global Rally in Stockholm in 2019 more than 15,000 people came together, 148 of them from Nigeria.",
				Source: "ThisDay newspaper, 21 June 2019", URL: "https://www.thisdaylive.com/2019/06/21/daniel-ikechukwu-empowering-the-world-through-forever-nigeria"},
			// Forever's own statement of 2023. It must stand wherever income comes up.
			{Text: "Most people who buy from Forever join for the discount. In an average month about 1 in 10 of them earned a bonus, so what someone earns depends on their own sales and work.",
				Source: "Forever's Income Disclosure Statement, 2023"},
		},
		Steps: []Step{
			{Key: "price_and_delivery", ToDo: "Send the total with delivery and how to pay", Topics: []string{TopicBuy}, Goal: "their order, with the full amount known before they pay",
				Title: "Get the full price to your town", Benefit: "Tell me the product and your town. I'll send you the total with the best courier for you and how to pay, so there are no surprises.",
				Button: "Send me the total", Done: "Thank you! The total with delivery comes to you on {phone}.",
				Ask: Field{Name: "wants", Label: "Which product, and your town", Placeholder: "e.g. aloe gel, Kisumu"}},
			{Key: "match", ToDo: "Send two or three picks with prices", Topics: []string{TopicAdvice}, Goal: "the products that really fit them",
				Title: "Let me put your set together", Benefit: "Tell me what you'd like to look after, such as skin, hair, teeth or everyday nutrition. I'll pick two or three products for you, with prices.",
				Button: "Pick my products", Done: "Thank you! Your picks and prices come to you on {phone}.",
				Ask: Field{Name: "wants", Label: "What would you like to look after?", Options: []string{"Skin and face", "Hair and body", "Teeth and mouth", "Everyday nutrition", "Active days and sport", "The whole family"}}},
			// It never asks which illness: that is the visitor's own business.
			{Key: "ingredients", ToDo: "Send the full ingredient list, sugars included", Topics: []string{TopicHealth}, Goal: "the ingredient list in their hands, for their doctor to look at",
				Title: "Take the ingredient list to your doctor", Benefit: "I'll send you the full ingredient list of the product, sugars included, so your doctor can tell you whether it suits you.",
				Button: "Send me the list", Done: "Thank you! The ingredient list comes to you on {phone}.",
				Ask: Field{Name: "wants", Label: "Which product interests you?", Placeholder: "e.g. aloe gel. No need to write about your health."}},
			{Key: "call", Topics: []string{TopicBusiness}, Goal: "a one-to-one call with a Forever business owner", Title: "Talk to a Forever business owner"},
		},
	}
}
