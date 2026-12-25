"""Spoken announcements."""

from homeassistant.components.notify import NotifyEntity

from .coordinator import HearthEntity, discover


async def async_setup_entry(hass, entry, async_add_entities):
    discover(entry, async_add_entities, lambda c, d: [Announcement(c, d, "announcement")])


class Announcement(HearthEntity, NotifyEntity):
    async def async_send_message(self, message: str, title: str | None = None) -> None:
        await self.command("notify", message=f"{title}. {message}" if title else message)
