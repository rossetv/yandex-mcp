# yandex-mcp

<p align="center"><img src="docs/how-it-works.svg" alt="You ask Claude for a burger combo. It asks about the side, drink, sauce and extras in one message, then fills your Yandex Eats basket and shows the bill. You pay in Yandex Eats, or let Claude order." width="830"></p>

Claude does your [Yandex Eats](https://eda.yandex.kz) shopping, from supermarkets and restaurants. You say what you want, it fills your basket, and you pay.

> [!WARNING]
> **Unofficial.** Yandex did not make this and does not endorse it. It uses the calls Yandex Eats' own web app makes, which
> are not a public API and can change without notice. Yandex's terms may forbid automated use, so your account could be suspended.

## Ask for things like

- "Milk, eggs and 500 g of mince from the supermarket near me."
- "Who has oat milk, and for how much?"
- "Make the drink a Fanta."
- "Where is my order?"

It covers Kazakhstan; other countries' sites are [a setting](docs/settings.md) nobody has tried. Yandex Lavka is left out.

## Set it up

- [On your own computer](docs/own-computer.md): four commands, for you alone.
- [Hosted](docs/hosting.md): for claude.ai, your phone, or several people.

Either way you paste two cookies that [sign in to your whole Yandex account](docs/linking.md): mail, files, taxi and payments too.

## Documents

| To | Read |
|---|---|
| link your Yandex account | [Linking](docs/linking.md) |
| see what you can ask for | [Shopping](docs/shopping.md) |
| let Claude order and pay | [Ordering](docs/ordering.md) |
| change a setting | [Settings](docs/settings.md) |
| fix a problem | [When it breaks](docs/when-it-breaks.md) |
| change the code | [Contributing](CONTRIBUTING.md) |
| report a vulnerability | [Security](SECURITY.md) |

[GNU GPL](LICENSE). It began as a copy of [rossetv/wolt-mcp](https://github.com/rossetv/wolt-mcp).
