/** @type {import('tailwindcss').Config} */
module.exports = {
    content: ["./views/**/*.{html,js}"],
    theme: {
        container: {
            center: true,
        },
        extend: {},
    },
    plugins: [
        require('@tailwindcss/forms'),
    ],
}