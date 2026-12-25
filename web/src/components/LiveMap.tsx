import L from 'leaflet'
import { useEffect, useRef } from 'react'

interface Point {
  lat: number
  lng: number
  label: string
}

interface LiveMapProps {
  restaurant?: Point | null
  drop?: Point | null
  rider?: Point | null
}

function pinIcon(bg: string, text: string) {
  return L.divIcon({
    className: 'custom-map-pin',
    html: `<div style="background:${bg};color:#1c1917;border:2px solid #1c1917;border-radius:999px;padding:2px 8px;font-size:11px;font-weight:700;white-space:nowrap;box-shadow:0 2px 6px rgba(0,0,0,.18)">${text}</div>`,
    iconSize: [70, 24],
    iconAnchor: [35, 12],
  })
}

export function LiveMap({ restaurant, drop, rider }: LiveMapProps) {
  const containerRef = useRef<HTMLDivElement | null>(null)
  const mapRef = useRef<L.Map | null>(null)
  const layerRef = useRef<L.LayerGroup | null>(null)

  useEffect(() => {
    if (!containerRef.current || mapRef.current) return
    const map = L.map(containerRef.current, { zoomControl: true }).setView([28.6139, 77.209], 14)
    L.tileLayer('https://{s}.tile.openstreetmap.org/{z}/{x}/{y}.png', {
      attribution: '&copy; OpenStreetMap',
      maxZoom: 19,
    }).addTo(map)
    layerRef.current = L.layerGroup().addTo(map)
    mapRef.current = map
    return () => {
      map.remove()
      mapRef.current = null
    }
  }, [])

  useEffect(() => {
    const map = mapRef.current
    const group = layerRef.current
    if (!map || !group) return

    group.clearLayers()
    const pts: L.LatLngExpression[] = []

    if (restaurant) {
      L.marker([restaurant.lat, restaurant.lng], { icon: pinIcon('#fef3c7', 'Kitchen') })
        .bindPopup(restaurant.label)
        .addTo(group)
      pts.push([restaurant.lat, restaurant.lng])
    }
    if (drop) {
      L.marker([drop.lat, drop.lng], { icon: pinIcon('#dcfce7', 'Drop') })
        .bindPopup(drop.label)
        .addTo(group)
      pts.push([drop.lat, drop.lng])
    }
    if (rider) {
      L.marker([rider.lat, rider.lng], { icon: pinIcon('#fecaca', 'Rider') })
        .bindPopup(rider.label)
        .addTo(group)
      pts.push([rider.lat, rider.lng])
    }

    if (restaurant && drop) {
      L.polyline(
        [
          [restaurant.lat, restaurant.lng],
          [drop.lat, drop.lng],
        ],
        { color: '#a8a29e', dashArray: '6 6', weight: 2 }
      ).addTo(group)
    }

    if (rider && drop) {
      L.polyline(
        [
          [rider.lat, rider.lng],
          [drop.lat, drop.lng],
        ],
        { color: '#dc2626', weight: 3 }
      ).addTo(group)
    }

    if (pts.length > 1) {
      map.fitBounds(L.latLngBounds(pts), { padding: [36, 36], maxZoom: 16 })
    } else if (pts.length === 1) {
      map.setView(pts[0], 15)
    }
  }, [restaurant, drop, rider])

  return <div ref={containerRef} className="map-box" />
}
